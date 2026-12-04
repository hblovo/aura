package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// GetAgentsInstructions 先载入用户规则，再载入最近 Git 根到工作区之间各层规则。
func GetAgentsInstructions(ctx context.Context, ws Workspace, home string) (string, error) {
	var rules strings.Builder
	global := filepath.Join(home, ".agents", "AGENTS.md")
	if err := appendInstruction(ctx, ws, &rules, global, "用户全局规则，项目目录规则优先"); err != nil {
		slog.Warn("读取全局 AGENTS.md 失败", "error", err)
	}
	dir := ws.GetRootDirectory()
	chain := []string{dir}
	for parent := dir; ; {
		_, err := os.Stat(filepath.Join(parent, ".git"))
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		next := filepath.Dir(parent)
		if parent == next {
			chain = chain[:1]
			break
		}
		parent = next
		chain = append(chain, parent)
	}
	slices.Reverse(chain)
	return directoryRules(ctx, ws, &rules, chain)
}

// GetFileInstructions 返回读取工作区子目录文件时额外适用的目录规则。
func GetFileInstructions(ctx context.Context, ws Workspace, path string) (string, error) {
	root := ws.GetRootDirectory()
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	dir := filepath.Dir(path)
	rel, err := filepath.Rel(root, dir)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return "", nil
	}
	var chain []string
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		root = filepath.Join(root, part)
		chain = append(chain, root)
	}
	return directoryRules(ctx, ws, new(strings.Builder), chain)
}

func directoryRules(ctx context.Context, ws Workspace, rules *strings.Builder, chain []string) (string, error) {
	for _, dir := range chain {
		if err := appendInstruction(ctx, ws, rules, filepath.Join(dir, "AGENTS.md"), "适用于所在目录及后代，更深目录规则优先"); err != nil {
			return "", err
		}
	}
	return rules.String(), nil
}
func appendInstruction(ctx context.Context, ws Workspace, b *strings.Builder, path, scope string) error {
	body, truncated, err := ws.ReadFile(ctx, path, 64<<10)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if truncated {
		return fmt.Errorf("%s exceeds 64 KiB", path)
	}
	fmt.Fprintf(b, "\n%s (%s)\n%s\n", path, scope, body)
	return nil
}
