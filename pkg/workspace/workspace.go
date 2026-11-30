// Package workspace 定义执行环境的工作区抽象：读写文件、列目录与运行命令。
package workspace

import (
	"context"
	"errors"
	"io/fs"
	"time"
)

// ErrOutsideWorkspace 表示写入目标超出了工作区根目录。
var ErrOutsideWorkspace = errors.New("path is outside workspace root")

// DirectoryEntry 描述目录中的直接子项。
type DirectoryEntry struct {
	Name  string
	IsDir bool
	Size  int64
}

// CommandRequest 描述一次命令执行参数。
type CommandRequest struct {
	Command   string
	Directory string
	Timeout   time.Duration
}

// CommandResult 保存命令执行结束后的输出与退出码。
type CommandResult struct {
	Output    string
	ExitCode  int
	TimedOut  bool
	Truncated bool
}

// Workspace 是工具真正打交道的执行环境；实现可被多个并发工具安全调用。
type Workspace interface {
	// GetRootDirectory 返回工作区根目录的绝对路径。
	GetRootDirectory() string
	// ReadFile 读取指定路径的文本内容（支持相对根目录路径或绝对路径），超过 limit 字节时截断。
	ReadFile(ctx context.Context, path string, limit int) (string, bool, error)
	// WriteFile 写入完整文件内容，只允许写入工作区根目录之内。
	WriteFile(ctx context.Context, path string, content []byte, mode fs.FileMode) error
	// ReadDirectory 返回目录的直接子项列表。
	ReadDirectory(ctx context.Context, path string) ([]DirectoryEntry, error)
	// RunCommand 在工作区内运行 bash 命令，支持超时与进程组清理。
	RunCommand(ctx context.Context, request CommandRequest) (CommandResult, error)
}
