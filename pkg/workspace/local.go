package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	target := w.resolvePath(path)
	if !w.isWithinRoot(target) {
		return ErrOutsideWorkspace
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if mode == 0 {
		mode = 0o644
	}
	return os.WriteFile(target, content, mode)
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

	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output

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

	raw := output.Bytes()
	truncated := len(raw) > defaultOutputLimit
	if truncated {
		raw = raw[:defaultOutputLimit]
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

	return CommandResult{
		Output:    string(raw),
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

func (w *localWorkspaceImpl) isWithinRoot(target string) bool {
	rel, err := filepath.Rel(w.opt.RootDirectory, target)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}
