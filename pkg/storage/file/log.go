// Package file 实现基于 JSON Lines 文件的 LogStorage。
package file

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hblovo/aura/pkg/storage"
)

type logPage = storage.Page[storage.LogEntry, storage.Ordinal]

type streamKey struct {
	path     storage.StreamPath
	streamID storage.StreamID
}

type streamState struct {
	inUse       chan struct{}
	hasTail     bool
	lastOrdinal storage.Ordinal
	fileInfo    os.FileInfo
	pageCursor  storage.Ordinal
	pageOffset  int64
}

// 只有同一份日志的已校验前缀才能跳过。日志被截断或替换后重新读取。
func (st *streamState) lockFile(ctx context.Context, f *os.File, mode int) error {
	// 跨实例读写同一条流时，等待系统锁也要响应取消。
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err == syscall.EINTR {
			continue
		}
		if err != syscall.EWOULDBLOCK {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}

	info, err := f.Stat()
	if err != nil {
		return err
	}
	if prev := st.fileInfo; prev == nil || prev.Size() != info.Size() || !prev.ModTime().Equal(info.ModTime()) || !os.SameFile(prev, info) {
		st.hasTail = false
		st.pageCursor, st.pageOffset = 0, 0
	}
	st.fileInfo = info
	return nil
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

func (s *fileLogStorageImpl) Append(ctx context.Context, path storage.StreamPath, streamID storage.StreamID, payloads ...json.RawMessage) (infos []storage.LogEntryInfo, err error) {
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

	st, err := s.acquireStream(ctx, path, streamID)
	if err != nil {
		return nil, err
	}
	defer func() { <-st.inUse }()

	streamFile := s.streamFilePath(path, streamID)
	if err := os.MkdirAll(filepath.Dir(streamFile), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(streamFile, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			st.fileInfo = nil
			infos, err = nil, errors.Join(err, closeErr)
		}
	}()
	if err := st.lockFile(ctx, f, syscall.LOCK_EX); err != nil {
		return nil, err
	}
	if !st.hasTail {
		if _, err := st.readPage(ctx, f, ^storage.Ordinal(0), 0); err != nil {
			return nil, err
		}
	}
	if ^storage.Ordinal(0)-st.lastOrdinal < storage.Ordinal(len(payloads)) {
		return nil, errors.New("log ordinal overflow")
	}

	now := time.Now().UnixMilli()
	nextOrdinal := st.lastOrdinal
	infos = make([]storage.LogEntryInfo, 0, len(payloads))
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

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	st.hasTail = false
	if _, err := f.Write(batch.Bytes()); err != nil {
		return nil, errors.Join(err, f.Truncate(st.fileInfo.Size()))
	}
	if err := f.Sync(); err != nil {
		return nil, errors.Join(err, f.Truncate(st.fileInfo.Size()))
	}
	// 写入已经刷盘。无法取得缓存依据时，留给下次访问重新校验。
	st.fileInfo, _ = f.Stat()
	st.lastOrdinal = nextOrdinal
	st.hasTail = st.fileInfo != nil
	return infos, nil
}

func (s *fileLogStorageImpl) List(ctx context.Context, request storage.ListLogEntriesRequest) (logPage, error) {
	if err := ctx.Err(); err != nil {
		return logPage{}, err
	}
	if err := validateSegment(string(request.Path)); err != nil {
		return logPage{}, fmt.Errorf("invalid stream path: %w", err)
	}
	if err := validateSegment(string(request.StreamID)); err != nil {
		return logPage{}, fmt.Errorf("invalid stream id: %w", err)
	}

	s.dirMu.RLock()
	defer s.dirMu.RUnlock()

	st, err := s.acquireStream(ctx, request.Path, request.StreamID)
	if err != nil {
		return logPage{}, err
	}
	defer func() { <-st.inUse }()

	f, err := os.Open(s.streamFilePath(request.Path, request.StreamID))
	if errors.Is(err, os.ErrNotExist) {
		return logPage{}, nil
	}
	if err != nil {
		return logPage{}, err
	}
	defer f.Close()

	if err := st.lockFile(ctx, f, syscall.LOCK_SH); err != nil {
		return logPage{}, err
	}
	return st.readPage(ctx, f, request.Cursor, request.Limit)
}

// readPage 只记住一个分页位置。跳页或倒序读取时，仍从不晚于目标的已校验位置开始。
func (st *streamState) readPage(ctx context.Context, f *os.File, cursor storage.Ordinal, limit int) (logPage, error) {
	var page logPage
	var previous storage.Ordinal
	if st.pageCursor > 0 && cursor >= st.pageCursor {
		if _, err := f.Seek(st.pageOffset, io.SeekStart); err != nil {
			return page, err
		}
		previous = st.pageCursor
	}
	// 历史恢复常含长消息，扩大读缓冲可避免逐行拼接多段临时切片。
	bufferSize := 4 << 10
	if limit <= 0 || limit >= 64 {
		bufferSize = 32 << 10
	}
	reader := bufio.NewReaderSize(f, int(min(int64(bufferSize), st.fileInfo.Size())))
	for {
		if err := ctx.Err(); err != nil {
			return logPage{}, err
		}
		entry, err := readLogEntry(reader, previous)
		if err == io.EOF {
			st.lastOrdinal, st.hasTail = previous, true
			return page, nil
		}
		if err != nil {
			return logPage{}, err
		}
		if limit > 0 && len(page.Items) == limit {
			page.Next = previous
			return page, nil
		}
		previous = entry.Ordinal
		if previous <= cursor {
			continue
		}
		page.Items = append(page.Items, entry)
		if len(page.Items) == limit {
			// 在预读下一条前记下实际位置，扣除 bufio 已缓存但未消费的字节。
			pos, err := f.Seek(0, io.SeekCurrent)
			if err != nil {
				return logPage{}, err
			}
			st.pageCursor, st.pageOffset = previous, pos-int64(reader.Buffered())
		}
	}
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

// 同一流的前一个请求可能还在等其他进程释放文件锁，后续请求可独立取消。
func (s *fileLogStorageImpl) acquireStream(ctx context.Context, path storage.StreamPath, streamID storage.StreamID) (*streamState, error) {
	key := streamKey{path: path, streamID: streamID}
	s.mapMu.Lock()
	st := s.streams[key]
	if st == nil {
		st = &streamState{inUse: make(chan struct{}, 1)}
		s.streams[key] = st
	}
	s.mapMu.Unlock()
	select {
	case st.inUse <- struct{}{}:
		return st, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *fileLogStorageImpl) streamFilePath(path storage.StreamPath, streamID storage.StreamID) string {
	return filepath.Join(s.opt.RootDir, string(path), string(streamID)+".jsonl")
}

func readLogEntry(reader *bufio.Reader, previous storage.Ordinal) (storage.LogEntry, error) {
	for {
		line, err := reader.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			first := bytes.Clone(line)
			var rest []byte
			rest, err = reader.ReadBytes('\n')
			line = append(first, rest...)
		}
		if err == io.EOF && len(line) > 0 {
			return storage.LogEntry{}, errors.New("corrupt log entry: unterminated final line")
		}
		if err != nil {
			return storage.LogEntry{}, err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var entry storage.LogEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			return storage.LogEntry{}, fmt.Errorf("corrupt log entry: %w", err)
		}
		if len(entry.Payload) == 0 {
			return storage.LogEntry{}, errors.New("corrupt log entry: missing payload")
		}
		if entry.Ordinal <= previous {
			return storage.LogEntry{}, fmt.Errorf("corrupt log entry: non-monotonic ordinal %d after %d", entry.Ordinal, previous)
		}
		return entry, nil
	}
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
