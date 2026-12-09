package extension

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const pluginStateFileName = "plugins.json"

type pluginStateFile struct {
	Disabled []string `json:"disabled"`
}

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
			Name, Version, Description string
			Skills                     json.RawMessage
		}
		if err := json.Unmarshal(data, &manifest); err != nil {
			return m, fmt.Errorf("%s: %w", path, err)
		}
		if !validName.MatchString(manifest.Name) {
			return m, fmt.Errorf("%s: invalid plugin name %q", path, manifest.Name)
		}
		m.Name, m.Version, m.Description = manifest.Name, manifest.Version, manifest.Description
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
	// 同一配置目录上的安装、启停和目录快照共用文件锁，避免并发冲突或不一致窗口。
	unlock, err := lockConfigDirectory(dir)
	if err != nil {
		return "", err
	}
	defer unlock()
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

func readDisabledPlugins(dir string) (map[string]bool, error) {
	out := map[string]bool{}
	data, err := os.ReadFile(filepath.Join(dir, pluginStateFileName))
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	var state pluginStateFile
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("%s: %w", pluginStateFileName, err)
	}
	for _, id := range state.Disabled {
		if id != "" {
			out[id] = true
		}
	}
	return out, nil
}

func writeDisabledPluginsAtomic(dir string, disabled map[string]bool) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	ids := slices.Sorted(maps.Keys(disabled))
	if ids == nil {
		ids = []string{}
	}
	data, err := json.MarshalIndent(pluginStateFile{Disabled: ids}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".plugins-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, pluginStateFileName)); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func lockConfigDirectory(dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".plugins.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock extension directory: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func lockConfigDirectoryShared(dir string) (func(), error) {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return func() {}, nil
	} else if err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, ".plugins.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		// 只读配置目录无法创建锁文件时，退化为只读打开已有锁文件或无锁只读。
		f, err = os.Open(lockPath)
		if errors.Is(err, fs.ErrNotExist) {
			return func() {}, nil
		}
		if err != nil {
			return nil, err
		}
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock extension directory: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// LoadCatalogSnapshot 在同一次共享读锁内一致读取目录版本、已安装插件清单与有效扩展目录。
func LoadCatalogSnapshot(dir, workspace, home string) (*CatalogSnapshot, error) {
	unlock, err := lockConfigDirectoryShared(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	version, err := GetCatalogVersion(dir)
	if err != nil {
		return nil, err
	}
	disabled, disabledErr := readDisabledPlugins(dir)
	if disabled == nil {
		disabled = map[string]bool{}
	}
	plugins, listErr := listInstalledPluginsLocked(dir, disabled)
	if listErr != nil {
		return nil, listErr
	}
	if disabledErr != nil {
		return &CatalogSnapshot{
			Version: version,
			Plugins: plugins,
			Err:     disabledErr,
		}, nil
	}
	cat, catErr := loadCatalogWithDisabled(dir, workspace, home, version, disabled)
	return &CatalogSnapshot{
		Version: version,
		Plugins: plugins,
		Catalog: cat,
		Err:     catErr,
	}, nil
}

// GetCatalogVersion 计算用户扩展配置目录与插件启停状态的确定性版本指纹。
func GetCatalogVersion(dir string) (string, error) {
	h := sha256.New()
	writeFile := func(label, path string) {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(h, "%s:absent\n", label)
			return
		}
		if err != nil {
			fmt.Fprintf(h, "%s:err:%s\n", label, err.Error())
			return
		}
		fmt.Fprintf(h, "%s:%d:", label, len(data))
		_, _ = h.Write(data)
		_, _ = h.Write([]byte("\n"))
	}
	writeFile("state", filepath.Join(dir, pluginStateFileName))
	for _, sub := range []string{"hooks", "mcp_servers"} {
		files, err := entries(filepath.Join(dir, sub))
		if err != nil {
			return "", err
		}
		for _, entry := range files {
			if strings.HasPrefix(entry.Name(), ".") || entry.IsDir() {
				continue
			}
			ext := filepath.Ext(entry.Name())
			if ext != ".yaml" && ext != ".yml" {
				continue
			}
			writeFile(sub+"/"+entry.Name(), filepath.Join(dir, sub, entry.Name()))
		}
	}
	plugins, err := entries(filepath.Join(dir, "plugins"))
	if err != nil {
		return "", err
	}
	for _, entry := range plugins {
		if strings.HasPrefix(entry.Name(), ".") || !entry.IsDir() {
			continue
		}
		id := entry.Name()
		fmt.Fprintf(h, "plugin:%s\n", id)
		pdir := filepath.Join(dir, "plugins", id)
		for _, rel := range []string{
			".aura-plugin/plugin.yaml",
			".openvaala-plugin/plugin.yaml",
			".codex-plugin/plugin.json",
			".claude-plugin/plugin.json",
		} {
			writeFile("plugin/"+id+"/"+rel, filepath.Join(pdir, rel))
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:16]), nil
}

// ListInstalledPlugins 独立扫描用户插件目录，即使单个插件清单损坏也能定位、报告错误并支持停用。
func ListInstalledPlugins(dir string) ([]InstalledPlugin, string, error) {
	unlock, err := lockConfigDirectoryShared(dir)
	if err != nil {
		return nil, "", err
	}
	defer unlock()
	version, err := GetCatalogVersion(dir)
	if err != nil {
		return nil, "", err
	}
	disabled, err := readDisabledPlugins(dir)
	if err != nil {
		return nil, version, err
	}
	plugins, err := listInstalledPluginsLocked(dir, disabled)
	return plugins, version, err
}

func listInstalledPluginsLocked(dir string, disabled map[string]bool) ([]InstalledPlugin, error) {
	standaloneServers := map[string]bool{}
	if files, err := entries(filepath.Join(dir, "mcp_servers")); err == nil {
		for _, entry := range files {
			if strings.HasPrefix(entry.Name(), ".") || entry.IsDir() {
				continue
			}
			ext := filepath.Ext(entry.Name())
			if ext != ".yaml" && ext != ".yml" {
				continue
			}
			var s MCPServer
			if readYAML(filepath.Join(dir, "mcp_servers", entry.Name()), &s) == nil && s.ID != "" {
				standaloneServers[s.ID] = true
			}
		}
	}
	files, err := entries(filepath.Join(dir, "plugins"))
	if err != nil {
		return nil, err
	}
	result := []InstalledPlugin{}
	for _, entry := range files {
		if strings.HasPrefix(entry.Name(), ".") || !entry.IsDir() {
			continue
		}
		id := entry.Name()
		pdir := filepath.Join(dir, "plugins", id)
		enabled := !disabled[id]
		item := InstalledPlugin{
			ID:      id,
			Name:    id,
			Enabled: enabled,
			Status:  "disabled",
		}
		if enabled {
			item.Status = "enabled"
		}
		manifest, err := readManifest(pdir)
		if err != nil {
			item.Error = sanitizePluginError(err)
			if enabled {
				item.Status = "error"
			}
			result = append(result, item)
			continue
		}
		item.Name = cmp.Or(manifest.Name, id)
		item.Version = manifest.Version
		item.Description = manifest.Description
		if manifest.Name != id {
			item.Error = "插件清单名称与安装目录标识不一致"
			if enabled {
				item.Status = "error"
			}
			result = append(result, item)
			continue
		}
		probe := &Catalog{Skills: map[string]Skill{}, Hooks: map[string][]Hook{}}
		if err := probe.loadPlugin(pdir, manifest); err != nil {
			item.Error = sanitizePluginError(err)
			if enabled {
				item.Status = "error"
			}
			result = append(result, item)
			continue
		}
		item.Skills = slices.Sorted(maps.Keys(probe.Skills))
		for _, event := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop"} {
			for _, hook := range probe.Hooks[event] {
				matcher := cmp.Or(hook.Pattern, "全部匹配")
				item.Hooks = append(item.Hooks, fmt.Sprintf("%s (%s)", event, matcher))
			}
		}
		for _, srv := range probe.Servers {
			item.Servers = append(item.Servers, srv.ID)
			if standaloneServers[srv.ID] {
				item.OverriddenServers = append(item.OverriddenServers, srv.ID)
			}
		}
		result = append(result, item)
	}
	return result, nil
}

// SetPluginEnabled 串行处理指定配置目录的插件启停变更，校验候选目录后原子替换状态文件。
// expectedVersion 非空时执行乐观并发检查，不一致返回 ErrVersionConflict。
func SetPluginEnabled(dir, id string, enabled bool, expectedVersion string) (PluginToggleResult, error) {
	if id == "" || strings.HasPrefix(id, ".") || strings.ContainsAny(id, "/\\") {
		return PluginToggleResult{}, ErrPluginNotFound
	}
	unlock, err := lockConfigDirectory(dir)
	if err != nil {
		return PluginToggleResult{}, err
	}
	defer unlock()

	info, err := os.Stat(filepath.Join(dir, "plugins", id))
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return PluginToggleResult{}, ErrPluginNotFound
	}
	if err != nil {
		return PluginToggleResult{}, err
	}

	currentVersion, err := GetCatalogVersion(dir)
	if err != nil {
		return PluginToggleResult{}, err
	}
	if expectedVersion != "" && expectedVersion != currentVersion {
		return PluginToggleResult{}, ErrVersionConflict
	}

	disabled, err := readDisabledPlugins(dir)
	if err != nil {
		return PluginToggleResult{}, err
	}
	if (!disabled[id]) == enabled {
		return PluginToggleResult{ID: id, Enabled: enabled, Version: currentVersion}, nil
	}

	candidateDisabled := maps.Clone(disabled)
	if enabled {
		delete(candidateDisabled, id)
		candidate := &Catalog{Skills: map[string]Skill{}, Hooks: map[string][]Hook{}}
		if err := candidate.loadDefinitionsWithDisabled(dir, candidateDisabled); err != nil {
			return PluginToggleResult{}, fmt.Errorf("%w: %s", ErrInvalidCatalog, sanitizePluginError(err))
		}
	} else {
		candidateDisabled[id] = true
	}

	if err := writeDisabledPluginsAtomic(dir, candidateDisabled); err != nil {
		return PluginToggleResult{}, err
	}
	nextVersion, err := GetCatalogVersion(dir)
	if err != nil {
		return PluginToggleResult{}, err
	}
	return PluginToggleResult{ID: id, Enabled: enabled, Version: nextVersion}, nil
}

func sanitizePluginError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "missing plugin manifest"):
		return "缺少插件清单文件"
	case strings.Contains(msg, "invalid plugin name"):
		return "插件清单名称格式无效"
	case strings.Contains(msg, "must match directory"):
		return "插件清单名称与安装目录标识不一致"
	case strings.Contains(msg, "duplicate MCP server"):
		return "与其他已启用插件存在同名 MCP 服务冲突"
	case strings.Contains(msg, "unknown MCP type"):
		return "包含不支持的 MCP 传输类型"
	case strings.Contains(msg, "invalid MCP"):
		return "包含无效的 MCP 服务配置"
	case strings.Contains(msg, "missing hook script"):
		return "缺少插件声明的 Hook 脚本文件"
	case strings.Contains(msg, "plugin script must be inside"):
		return "Hook 脚本路径超出插件目录"
	case strings.Contains(msg, "skills must be inside"):
		return "技能路径超出插件目录"
	case strings.Contains(msg, "unsupported hook event") || strings.Contains(msg, "invalid ") && strings.Contains(msg, "hook"):
		return "包含无效的 Hook 配置"
	default:
		return "插件清单或扩展配置格式无效"
	}
}
