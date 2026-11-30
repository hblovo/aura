package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultReadLimit   = 64 * 1024
	defaultOutputLimit = 32 * 1024
	defaultCmdTimeout  = 60 * time.Second
)

// localWorkspaceImpl 是基于本机文件系统与 bash 的 Workspace 实现。
type localWorkspaceImpl struct {
	opt LocalWorkspaceOpt
}

// LocalWorkspaceOpt 是本机工作区的只读配置。
type LocalWorkspaceOpt struct {
	RootDirectory string
}

// NewLocalWorkspaceOpt 构造本机工作区配置。
func NewLocalWorkspaceOpt(rootDirectory string) LocalWorkspaceOpt {
	return LocalWorkspaceOpt{RootDirectory: rootDirectory}
}

// NewLocalWorkspace 创建并校验本机工作区。
func NewLocalWorkspace(opt LocalWorkspaceOpt) (Workspace, error) {
	if strings.TrimSpace(opt.RootDirectory) == "" {
		return nil, errors.New("root directory is required")
	}
	absRoot, err := filepath.Abs(opt.RootDirectory)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", absRoot)
	}
	resolvedRoot, err := filepath.EvalSymlinks(absRoot)
	if err == nil {
		absRoot = resolvedRoot
	}
	return &localWorkspaceImpl{opt: LocalWorkspaceOpt{RootDirectory: absRoot}}, nil
}

func (w *localWorkspaceImpl) GetRootDirectory() string {
	return w.opt.RootDirectory
}

func (w *localWorkspaceImpl) ReadFile(ctx context.Context, path string, limit int) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if limit <= 0 {
		limit = defaultReadLimit
	}
	target := w.resolvePath(path)
	f, err := os.Open(target)
	if err != nil {
		return "", false, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return "", false, err
	}
	truncated := len(data) > limit
	if truncated {
		data = data[:limit]
	}
	return string(data), truncated, nil
}

func (w *localWorkspaceImpl) WriteFile(ctx context.Context, path string, content []byte, mode fs.FileMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rel, err := w.relativeWithinRoot(path)
	if err != nil {
		return err
	}
	if mode == 0 {
		mode = 0o644
	}

	root, err := os.OpenRoot(w.opt.RootDirectory)
	if err != nil {
		return err
	}
	defer root.Close()

	// 逐层在有根目录内创建父目录，防止通过符号链接逃逸到根目录之外。
	dir := filepath.Dir(rel)
	if dir != "." && dir != "" {
		if err := mkdirAllInRoot(root, dir); err != nil {
			return err
		}
	}

	f, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		if isRootEscapeError(err) {
			return ErrOutsideWorkspace
		}
		return err
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func (w *localWorkspaceImpl) ReadDirectory(ctx context.Context, path string) ([]DirectoryEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	target := w.resolvePath(path)
	entries, err := os.ReadDir(target)
	if err != nil {
		return nil, err
	}
	result := make([]DirectoryEntry, 0, len(entries))
	for _, entry := range entries {
		var size int64
		if info, err := entry.Info(); err == nil {
			size = info.Size()
		}
		result = append(result, DirectoryEntry{
			Name:  entry.Name(),
			IsDir: entry.IsDir(),
			Size:  size,
		})
	}
	return result, nil
}

func (w *localWorkspaceImpl) RunCommand(ctx context.Context, request CommandRequest) (CommandResult, error) {
	if strings.TrimSpace(request.Command) == "" {
		return CommandResult{}, errors.New("command is required")
	}
	timeout := request.Timeout
	if timeout <= 0 {
		timeout = defaultCmdTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	dir := w.opt.RootDirectory
	if strings.TrimSpace(request.Directory) != "" {
		dir = w.resolvePath(request.Directory)
	}

	cmd := exec.Command("bash", "-c", request.Command)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// 执行期间即限制内存保留上限，同时持续排空管道防止子进程阻塞。
	output := newLimitedBuffer(defaultOutputLimit)
	cmd.Stdout = output
	cmd.Stderr = output

	if err := cmd.Start(); err != nil {
		return CommandResult{}, err
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	var waitErr error
	timedOut := false
	select {
	case waitErr = <-done:
	case <-runCtx.Done():
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		waitErr = <-done
	}

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	raw, truncated := output.Snapshot()
	return CommandResult{
		Output:    raw,
		ExitCode:  exitCode,
		TimedOut:  timedOut,
		Truncated: truncated,
	}, nil
}

func (w *localWorkspaceImpl) resolvePath(path string) string {
	if strings.TrimSpace(path) == "" || path == "." {
		return w.opt.RootDirectory
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Clean(filepath.Join(w.opt.RootDirectory, path))
}

func (w *localWorkspaceImpl) relativeWithinRoot(path string) (string, error) {
	target := w.resolvePath(path)
	rel, err := filepath.Rel(w.opt.RootDirectory, target)
	if err != nil {
		return "", ErrOutsideWorkspace
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", ErrOutsideWorkspace
	}
	return rel, nil
}

func mkdirAllInRoot(root *os.Root, relDir string) error {
	parts := strings.Split(filepath.Clean(relDir), string(filepath.Separator))
	cur := ""
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur = filepath.Join(cur, p)
		}
		if err := root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			if isRootEscapeError(err) {
				return ErrOutsideWorkspace
			}
			// 已存在且为目录时继续，否则返回错误（例如符号链接指向根外）。
			info, statErr := root.Stat(cur)
			if statErr != nil {
				if isRootEscapeError(statErr) {
					return ErrOutsideWorkspace
				}
				return err
			}
			if !info.IsDir() {
				return err
			}
		}
	}
	return nil
}

func isRootEscapeError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "escapes from parent") || strings.Contains(msg, "outside")
}

// limitedBuffer 在写入期间即截断并丢弃超出上限的字节，保证内存占用有严格上界。
type limitedBuffer struct {
	mu        sync.Mutex
	limit     int
	buf       []byte
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	return &limitedBuffer{limit: limit}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.limit - len(b.buf)
	if remaining <= 0 {
		if len(p) > 0 {
			b.truncated = true
		}
		return len(p), nil
	}
	if len(p) > remaining {
		b.buf = append(b.buf, p[:remaining]...)
		b.truncated = true
	} else {
		b.buf = append(b.buf, p...)
	}
	return len(p), nil
}

func (b *limitedBuffer) Snapshot() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf), b.truncated
}
