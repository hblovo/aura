// Package file 实现基于 JSON Lines 文件的 LogStorage。
package file

import (
	"bufio"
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

// fileLogStorageImpl 按 <root>/<path>/<streamID>.jsonl 保存只追加日志流。
type fileLogStorageImpl struct {
	opt FileLogStorageOpt
	mu  sync.Mutex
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
	return &fileLogStorageImpl{opt: opt}, nil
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

	s.mu.Lock()
	defer s.mu.Unlock()

	streamFile := s.streamFilePath(path, streamID)
	if err := os.MkdirAll(filepath.Dir(streamFile), 0o755); err != nil {
		return nil, err
	}

	lastOrdinal, err := readLastOrdinal(streamFile)
	if err != nil {
		return nil, err
	}

	f, err := os.OpenFile(streamFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	now := time.Now().UnixMilli()
	infos := make([]storage.LogEntryInfo, 0, len(payloads))
	for _, payload := range payloads {
		if !json.Valid(payload) {
			return nil, errors.New("payload is not valid json")
		}
		lastOrdinal++
		entry := storage.LogEntry{
			Ordinal:   lastOrdinal,
			UpdatedAt: now,
			Payload:   payload,
		}
		line, err := json.Marshal(entry)
		if err != nil {
			return nil, err
		}
		if _, err := f.Write(append(line, '\n')); err != nil {
			return nil, err
		}
		infos = append(infos, storage.LogEntryInfo{
			Ordinal:   lastOrdinal,
			UpdatedAt: now,
		})
	}

	if err := f.Sync(); err != nil {
		return nil, err
	}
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

	s.mu.Lock()
	defer s.mu.Unlock()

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

	s.mu.Lock()
	defer s.mu.Unlock()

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

	s.mu.Lock()
	defer s.mu.Unlock()

	return os.RemoveAll(filepath.Join(s.opt.RootDir, string(path)))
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
