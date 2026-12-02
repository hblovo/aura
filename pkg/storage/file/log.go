// Package file 实现基于 JSON Lines 文件的 LogStorage。
package file

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hblovo/aura/pkg/storage"
)

type streamKey struct {
	path     storage.StreamPath
	streamID storage.StreamID
}

type streamState struct {
	mu          sync.Mutex
	hasTail     bool
	lastOrdinal storage.Ordinal
}

// fileLogStorageImpl 按 <root>/<path>/<streamID>.jsonl 保存只追加日志流。
// 跨流读写并发互不阻塞，单流缓存已校验尾序号避免重复全量扫描，仅在 DeletePath 时持有目录写锁。
type fileLogStorageImpl struct {
	opt     FileLogStorageOpt
	dirMu   sync.RWMutex
	mapMu   sync.Mutex
	streams map[streamKey]*streamState
}

// FileLogStorageOpt 是文件日志存储的只读配置。
type FileLogStorageOpt struct {
	RootDir string
}

// NewFileLogStorageOpt 构造文件日志存储配置。
func NewFileLogStorageOpt(rootDir string) FileLogStorageOpt {
	return FileLogStorageOpt{RootDir: rootDir}
}

// NewFileLogStorage 创建基于 JSONL 文件的 LogStorage。
func NewFileLogStorage(opt FileLogStorageOpt) (storage.LogStorage, error) {
	if strings.TrimSpace(opt.RootDir) == "" {
		return nil, errors.New("root directory is required")
	}
	return &fileLogStorageImpl{
		opt:     opt,
		streams: make(map[streamKey]*streamState),
	}, nil
}

func (s *fileLogStorageImpl) Append(ctx context.Context, path storage.StreamPath, streamID storage.StreamID, payloads ...json.RawMessage) ([]storage.LogEntryInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateSegment(string(path)); err != nil {
		return nil, fmt.Errorf("invalid stream path: %w", err)
	}
	if err := validateSegment(string(streamID)); err != nil {
		return nil, fmt.Errorf("invalid stream id: %w", err)
	}
	if len(payloads) == 0 {
		return nil, errors.New("at least one payload is required")
	}

	// 落盘前先完整校验整批 Payload，避免后部非法 JSON 导致前半批已写入磁盘。
	for i, payload := range payloads {
		if !json.Valid(payload) {
			return nil, fmt.Errorf("payload[%d] is not valid json", i)
		}
	}

	s.dirMu.RLock()
	defer s.dirMu.RUnlock()

	st := s.getStreamState(path, streamID)
	st.mu.Lock()
	defer st.mu.Unlock()

	streamFile := s.streamFilePath(path, streamID)
	if !st.hasTail {
		last, err := readLastOrdinal(streamFile)
		if err != nil {
			return nil, err
		}
		st.lastOrdinal = last
		st.hasTail = true
	}

	now := time.Now().UnixMilli()
	nextOrdinal := st.lastOrdinal
	infos := make([]storage.LogEntryInfo, 0, len(payloads))
	var batch bytes.Buffer
	for _, payload := range payloads {
		nextOrdinal++
		entry := storage.LogEntry{
			Ordinal:   nextOrdinal,
			UpdatedAt: now,
			Payload:   payload,
		}
		line, err := json.Marshal(entry)
		if err != nil {
			return nil, err
		}
		batch.Write(line)
		batch.WriteByte('\n')
		infos = append(infos, storage.LogEntryInfo{
			Ordinal:   nextOrdinal,
			UpdatedAt: now,
		})
	}

	if err := os.MkdirAll(filepath.Dir(streamFile), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(streamFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}

	if _, err := f.Write(batch.Bytes()); err != nil {
		_ = f.Close()
		st.hasTail = false
		return nil, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		st.hasTail = false
		return nil, err
	}
	if err := f.Close(); err != nil {
		st.hasTail = false
		return nil, err
	}

	st.lastOrdinal = nextOrdinal
	return infos, nil
}

func (s *fileLogStorageImpl) List(ctx context.Context, request storage.ListLogEntriesRequest) (storage.Page[storage.LogEntry, storage.Ordinal], error) {
	if err := ctx.Err(); err != nil {
		return storage.Page[storage.LogEntry, storage.Ordinal]{}, err
	}
	if err := validateSegment(string(request.Path)); err != nil {
		return storage.Page[storage.LogEntry, storage.Ordinal]{}, fmt.Errorf("invalid stream path: %w", err)
	}
	if err := validateSegment(string(request.StreamID)); err != nil {
		return storage.Page[storage.LogEntry, storage.Ordinal]{}, fmt.Errorf("invalid stream id: %w", err)
	}

	s.dirMu.RLock()
	defer s.dirMu.RUnlock()

	st := s.getStreamState(request.Path, request.StreamID)
	st.mu.Lock()
	defer st.mu.Unlock()

	f, err := os.Open(s.streamFilePath(request.Path, request.StreamID))
	if errors.Is(err, os.ErrNotExist) {
		return storage.Page[storage.LogEntry, storage.Ordinal]{}, nil
	}
	if err != nil {
		return storage.Page[storage.LogEntry, storage.Ordinal]{}, err
	}
	defer f.Close()

	var items []storage.LogEntry
	var next storage.Ordinal
	var prevOrdinal storage.Ordinal

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry storage.LogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return storage.Page[storage.LogEntry, storage.Ordinal]{}, fmt.Errorf("corrupt log entry: %w", err)
		}
		if entry.Ordinal == 0 || entry.Ordinal <= prevOrdinal {
			return storage.Page[storage.LogEntry, storage.Ordinal]{}, fmt.Errorf("corrupt log entry: non-monotonic ordinal %d after %d", entry.Ordinal, prevOrdinal)
		}
		prevOrdinal = entry.Ordinal

		if entry.Ordinal <= request.Cursor {
			continue
		}
		if request.Limit > 0 && len(items) == request.Limit {
			next = items[len(items)-1].Ordinal
			break
		}
		items = append(items, entry)
	}
	if err := scanner.Err(); err != nil {
		return storage.Page[storage.LogEntry, storage.Ordinal]{}, err
	}
	return storage.Page[storage.LogEntry, storage.Ordinal]{Items: items, Next: next}, nil
}

func (s *fileLogStorageImpl) ListPaths(ctx context.Context) ([]storage.StreamPath, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.dirMu.RLock()
	defer s.dirMu.RUnlock()

	entries, err := os.ReadDir(s.opt.RootDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	paths := make([]storage.StreamPath, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && validateSegment(entry.Name()) == nil {
			paths = append(paths, storage.StreamPath(entry.Name()))
		}
	}
	return paths, nil
}

func (s *fileLogStorageImpl) DeletePath(ctx context.Context, path storage.StreamPath) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateSegment(string(path)); err != nil {
		return fmt.Errorf("invalid stream path: %w", err)
	}

	s.dirMu.Lock()
	defer s.dirMu.Unlock()

	s.mapMu.Lock()
	for key := range s.streams {
		if key.path == path {
			delete(s.streams, key)
		}
	}
	s.mapMu.Unlock()

	return os.RemoveAll(filepath.Join(s.opt.RootDir, string(path)))
}

func (s *fileLogStorageImpl) getStreamState(path storage.StreamPath, streamID storage.StreamID) *streamState {
	key := streamKey{path: path, streamID: streamID}
	s.mapMu.Lock()
	defer s.mapMu.Unlock()
	if st, ok := s.streams[key]; ok {
		return st
	}
	st := &streamState{}
	s.streams[key] = st
	return st
}

func (s *fileLogStorageImpl) streamFilePath(path storage.StreamPath, streamID storage.StreamID) string {
	return filepath.Join(s.opt.RootDir, string(path), string(streamID)+".jsonl")
}

func readLastOrdinal(filePath string) (storage.Ordinal, error) {
	f, err := os.Open(filePath)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()

	var last storage.Ordinal
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry storage.LogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return 0, fmt.Errorf("corrupt log entry: %w", err)
		}
		if entry.Ordinal == 0 || entry.Ordinal <= last {
			return 0, fmt.Errorf("corrupt log entry: non-monotonic ordinal %d after %d", entry.Ordinal, last)
		}
		last = entry.Ordinal
	}
	return last, scanner.Err()
}

func validateSegment(value string) error {
	if value == "" {
		return errors.New("must not be empty")
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return fmt.Errorf("contains disallowed character %q", r)
	}
	return nil
}
