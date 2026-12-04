package extension

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func readManifest(dir string) (pluginManifest, error) {
	var m pluginManifest
	for _, name := range []string{".aura-plugin", ".openvaala-plugin"} {
		path := filepath.Join(dir, name, "plugin.yaml")
		err := readYAML(path, &m)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return m, err
		}
		if !validName.MatchString(m.Name) {
			return m, fmt.Errorf("%s: invalid plugin name %q", path, m.Name)
		}
		return m, nil
	}
	for _, name := range []string{".codex-plugin", ".claude-plugin"} {
		path := filepath.Join(dir, name, "plugin.json")
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return m, err
		}
		var manifest struct {
			Name, Version string
			Skills        json.RawMessage
		}
		if err := json.Unmarshal(data, &manifest); err != nil {
			return m, fmt.Errorf("%s: %w", path, err)
		}
		if !validName.MatchString(manifest.Name) {
			return m, fmt.Errorf("%s: invalid plugin name %q", path, manifest.Name)
		}
		m.Name, m.Version = manifest.Name, manifest.Version
		if len(manifest.Skills) > 0 {
			var path string
			if err := json.Unmarshal(manifest.Skills, &path); err == nil && path != "" {
				m.SkillDirs = []string{path}
			} else if err := json.Unmarshal(manifest.Skills, &m.SkillDirs); err != nil {
				return m, err
			}
		}
		return m, nil
	}
	return m, fmt.Errorf("%s: missing plugin manifest", dir)
}

// InstallPlugin 从本机目录或 HTTPS Git 仓库获取插件，校验后一次发布到用户插件目录。
func InstallPlugin(ctx context.Context, dir, source string) (string, error) {
	plugins := filepath.Join(dir, "plugins")
	if err := os.MkdirAll(plugins, 0700); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(plugins, ".install-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	dest := filepath.Join(stage, "contents")
	if strings.HasPrefix(source, "https://") || strings.HasPrefix(source, "file://") {
		cmd := exec.CommandContext(ctx, "git", "clone", "--depth", "1", "--", source, dest)
		if output, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("clone plugin: %w: %s", err, output)
		}
		if err := os.RemoveAll(filepath.Join(dest, ".git")); err != nil {
			return "", err
		}
	} else {
		src, err := filepath.Abs(source)
		if err != nil {
			return "", err
		}
		src, err = filepath.EvalSymlinks(src)
		if err != nil {
			return "", err
		}
		if _, err := readManifest(src); err != nil {
			return "", err
		}
		realStage, err := filepath.EvalSymlinks(stage)
		if err != nil {
			return "", err
		}
		if err := filepath.WalkDir(src, func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if e.IsDir() && (path == realStage || e.Name() == ".git") {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(src, path)
			if err != nil {
				return err
			}
			out := filepath.Join(dest, rel)
			if e.IsDir() {
				return os.Mkdir(out, 0700)
			}
			if !e.Type().IsRegular() {
				return fmt.Errorf("unsupported plugin file %s", path)
			}
			return copyPluginFile(path, out)
		}); err != nil {
			return "", err
		}
	}
	m, err := readManifest(dest)
	if err != nil {
		return "", err
	}
	// 同一插件目录上的校验和发布共用文件锁，避免同时安装冲突的服务。
	lock, err := os.Open(plugins)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return "", fmt.Errorf("lock plugin directory: %w", err)
	}
	c := &Catalog{Skills: map[string]Skill{}, Hooks: map[string][]Hook{}}
	if err := c.loadDefinitions(dir); err != nil {
		return "", err
	}
	if err := c.loadPlugin(dest, m); err != nil {
		return "", err
	}
	target := filepath.Join(plugins, m.Name)
	if _, err := os.Lstat(target); err == nil {
		return "", fmt.Errorf("plugin %q is already installed", m.Name)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.Rename(dest, target); err != nil {
		return "", err
	}
	return m.Name, nil
}

func copyPluginFile(path, out string) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	dst, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm()&0700)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	return errors.Join(err, dst.Close())
}
