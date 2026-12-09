package workspace

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// MemoryIndexLimit 是每个记忆索引在一轮中载入的字节上限。
const MemoryIndexLimit = 8 << 10

// MemoryFiles 按用户和工作区分隔跨会话文件。第一次写入时才创建目录。
type MemoryFiles struct{ directory, projectDirectory string }

func NewMemoryFiles(configDir, workspaceDir string) MemoryFiles {
	return MemoryFiles{directory: filepath.Join(configDir, "memory"), projectDirectory: fmt.Sprintf("projects/%x", sha256.Sum256([]byte(filepath.Clean(workspaceDir))))}
}

func (m MemoryFiles) open(path string, write bool) (*os.Root, string, error) {
	scope, name, _ := strings.Cut(path, "/")
	if name == "" {
		name = "."
	}
	if !fs.ValidPath(name) || strings.Contains(name, "\\") {
		return nil, "", errors.New("invalid memory path")
	}
	switch scope {
	case "user":
	case "project":
		scope = m.projectDirectory
	default:
		return nil, "", errors.New("memory path must start with user/ or project/")
	}
	dir := filepath.Join(m.directory, scope)
	if write {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, "", err
		}
	}
	root, err := os.OpenRoot(dir)
	return root, name, err
}

func (m MemoryFiles) Read(path string, limit int) (string, bool, error) {
	if limit <= 0 {
		return "", false, errors.New("read limit must be positive")
	}
	root, name, err := m.open(path, false)
	if err != nil {
		return "", false, err
	}
	defer root.Close()
	file, err := root.Open(name)
	if err != nil {
		return "", false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", false, err
	}
	if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("invalid memory file %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	return string(data[:min(limit, len(data))]), len(data) > limit, err
}

func (m MemoryFiles) List(path string) (string, error) {
	if path == "" || path == "." {
		return "project/\nuser/\n", nil
	}
	root, name, err := m.open(path, false)
	if errors.Is(err, fs.ErrNotExist) && name == "." {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), name)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for _, entry := range entries {
		out.WriteString(entry.Name())
		if entry.IsDir() {
			out.WriteByte('/')
		}
		out.WriteByte('\n')
	}
	return out.String(), nil
}

// Write 以原子替换发布完整文件，并发读取只能看到某一次完整写入。
func (m MemoryFiles) Write(path, content string) error {
	root, name, err := m.open(path, true)
	if err != nil {
		return err
	}
	defer root.Close()
	if name == "." {
		return errors.New("expected memory filename")
	}
	parent := filepath.Dir(name)
	if err := root.MkdirAll(parent, 0700); err != nil {
		return err
	}
	stage := filepath.Join(parent, ".memory-"+rand.Text())
	tmp, err := root.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}

	defer root.Remove(stage)
	_, err = tmp.WriteString(content)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return root.Rename(stage, name)
}
