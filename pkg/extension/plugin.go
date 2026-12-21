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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const pluginStateFileName = "plugins.json"

type pluginStateFile struct {
	Disabled []string                `json:"disabled"`
	Sources  map[string]PluginSource `json:"sources,omitempty"`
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

func normalizePluginSubpath(raw string) (string, error) {
	sub := strings.TrimSpace(raw)
	if sub == "" || sub == "." {
		return "", nil
	}
	clean := filepath.Clean(filepath.FromSlash(sub))
	if !filepath.IsLocal(clean) || clean == "." {
		return "", fmt.Errorf("invalid plugin subpath %q", raw)
	}
	return filepath.ToSlash(clean), nil
}

func sanitizeSourceForView(src PluginSource) *PluginSource {
	cp := src
	if cp.Type == "git" && cp.Location != "" {
		if u, err := url.Parse(cp.Location); err == nil {
			u.User = nil
			u.RawQuery = ""
			u.Fragment = ""
			cp.Location = u.String()
		}
	}
	return &cp
}

func isGitSource(raw string) bool {
	return strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "file://")
}

func resolvePluginSubdir(root, subpath string) (string, error) {
	if subpath == "" {
		return root, nil
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(realRoot, filepath.FromSlash(subpath))
	realCandidate, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Errorf("plugin subpath %q: %w", subpath, err)
	}
	rel, err := filepath.Rel(realRoot, realCandidate)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("plugin subpath %q escapes source root", subpath)
	}
	return realCandidate, nil
}

func copyPluginTree(ctx context.Context, src, dest, skipDir string) error {
	return filepath.WalkDir(src, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.IsDir() && (skipDir != "" && path == skipDir || e.Name() == ".git") {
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
	})
}

func fetchPluginContent(ctx context.Context, stage, skipDir string, opt InstallPluginOpt) (string, PluginSource, error) {
	source := strings.TrimSpace(opt.Source)
	if source == "" {
		return "", PluginSource{}, errors.New("plugin source is required")
	}
	ref := strings.TrimSpace(opt.Ref)
	subpath, err := normalizePluginSubpath(opt.Subpath)
	if err != nil {
		return "", PluginSource{}, err
	}
	dest := filepath.Join(stage, "contents")

	if isGitSource(source) {
		repoDir := filepath.Join(stage, "repo")
		cloneArgs := []string{"clone", "--depth", "1"}
		if ref != "" {
			cloneArgs = append(cloneArgs, "--branch", ref)
		}
		cloneArgs = append(cloneArgs, "--", source, repoDir)
		cmd := exec.CommandContext(ctx, "git", cloneArgs...)
		if output, err := cmd.CombinedOutput(); err != nil {
			if ref == "" {
				return "", PluginSource{}, fmt.Errorf("clone plugin: %w: %s", err, output)
			}
			// ref 为提交 SHA 时 --branch 不可用，回退为完整克隆后检出。
			_ = os.RemoveAll(repoDir)
			fullClone := exec.CommandContext(ctx, "git", "clone", "--", source, repoDir)
			if out2, err2 := fullClone.CombinedOutput(); err2 != nil {
				return "", PluginSource{}, fmt.Errorf("clone plugin: %w: %s", err2, out2)
			}
			checkout := exec.CommandContext(ctx, "git", "-C", repoDir, "checkout", "--detach", ref)
			if out3, err3 := checkout.CombinedOutput(); err3 != nil {
				return "", PluginSource{}, fmt.Errorf("checkout plugin ref %q: %w: %s", ref, err3, out3)
			}
		}
		revOut, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "HEAD").Output()
		if err != nil {
			return "", PluginSource{}, fmt.Errorf("read plugin commit: %w", err)
		}
		commit := strings.TrimSpace(string(revOut))
		srcDir, err := resolvePluginSubdir(repoDir, subpath)
		if err != nil {
			return "", PluginSource{}, err
		}
		if _, err := readManifest(srcDir); err != nil {
			return "", PluginSource{}, err
		}
		if err := copyPluginTree(ctx, srcDir, dest, ""); err != nil {
			return "", PluginSource{}, err
		}
		return dest, PluginSource{
			Type:     "git",
			Location: source,
			Ref:      ref,
			Subpath:  subpath,
			Commit:   commit,
		}, nil
	}

	if ref != "" {
		return "", PluginSource{}, errors.New("--ref is only supported for git plugin sources")
	}
	absSrc, err := filepath.Abs(source)
	if err != nil {
		return "", PluginSource{}, err
	}
	realSrc, err := filepath.EvalSymlinks(absSrc)
	if err != nil {
		return "", PluginSource{}, err
	}
	srcDir, err := resolvePluginSubdir(realSrc, subpath)
	if err != nil {
		return "", PluginSource{}, err
	}
	if _, err := readManifest(srcDir); err != nil {
		return "", PluginSource{}, err
	}
	if err := copyPluginTree(ctx, srcDir, dest, skipDir); err != nil {
		return "", PluginSource{}, err
	}
	return dest, PluginSource{
		Type:     "local",
		Location: realSrc,
		Subpath:  subpath,
	}, nil
}

// InstallPlugin 从本机目录或 HTTPS Git 仓库获取插件，校验后一次发布到用户插件目录。
func InstallPlugin(ctx context.Context, dir, source string) (string, error) {
	return InstallPluginWithOptions(ctx, dir, InstallPluginOpt{Source: source})
}

// InstallPluginWithOptions 支持指定 Git ref 和仓库子路径，并记录来源元数据以便更新。
func InstallPluginWithOptions(ctx context.Context, dir string, opt InstallPluginOpt) (string, error) {
	plugins := filepath.Join(dir, "plugins")
	if err := os.MkdirAll(plugins, 0700); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(plugins, ".install-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	realStage, err := filepath.EvalSymlinks(stage)
	if err != nil {
		return "", err
	}
	dest, srcMeta, err := fetchPluginContent(ctx, stage, realStage, opt)
	if err != nil {
		return "", err
	}
	m, err := readManifest(dest)
	if err != nil {
		return "", err
	}
	// 同一配置目录上的安装、更新、卸载、启停和目录快照共用文件锁，避免并发冲突或不一致窗口。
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
	state, err := readPluginState(dir)
	if err != nil {
		return "", err
	}
	now := time.Now().UnixMilli()
	srcMeta.InstalledAt = now
	srcMeta.UpdatedAt = now
	state.Sources[m.Name] = srcMeta
	if err := os.Rename(dest, target); err != nil {
		return "", err
	}
	if err := writePluginStateAtomic(dir, state); err != nil {
		_ = os.RemoveAll(target)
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

type parsedPluginState struct {
	Disabled map[string]bool
	Sources  map[string]PluginSource
}

func readPluginState(dir string) (parsedPluginState, error) {
	out := parsedPluginState{
		Disabled: map[string]bool{},
		Sources:  map[string]PluginSource{},
	}
	data, err := os.ReadFile(filepath.Join(dir, pluginStateFileName))
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var state pluginStateFile
	if err := json.Unmarshal(data, &state); err != nil {
		return out, fmt.Errorf("%s: %w", pluginStateFileName, err)
	}
	for _, id := range state.Disabled {
		if id != "" {
			out.Disabled[id] = true
		}
	}
	for id, src := range state.Sources {
		if id != "" {
			out.Sources[id] = src
		}
	}
	return out, nil
}

func writePluginStateAtomic(dir string, state parsedPluginState) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	ids := slices.Sorted(maps.Keys(state.Disabled))
	if ids == nil {
		ids = []string{}
	}
	var sources map[string]PluginSource
	if len(state.Sources) > 0 {
		sources = state.Sources
	}
	data, err := json.MarshalIndent(pluginStateFile{Disabled: ids, Sources: sources}, "", "  ")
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
	state, stateErr := readPluginState(dir)
	plugins, listErr := listInstalledPluginsLocked(dir, state)
	if listErr != nil {
		return nil, listErr
	}
	if stateErr != nil {
		return &CatalogSnapshot{
			Version: version,
			Plugins: plugins,
			Err:     stateErr,
		}, nil
	}
	cat, catErr := loadCatalogWithDisabled(dir, workspace, home, version, state.Disabled)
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
	state, err := readPluginState(dir)
	if err != nil {
		return nil, version, err
	}
	plugins, err := listInstalledPluginsLocked(dir, state)
	return plugins, version, err
}

func listInstalledPluginsLocked(dir string, state parsedPluginState) ([]InstalledPlugin, error) {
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
		enabled := !state.Disabled[id]
		item := InstalledPlugin{
			ID:      id,
			Name:    id,
			Enabled: enabled,
			Status:  "disabled",
		}
		if src, ok := state.Sources[id]; ok {
			item.Source = sanitizeSourceForView(src)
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

	state, err := readPluginState(dir)
	if err != nil {
		return PluginToggleResult{}, err
	}
	if (!state.Disabled[id]) == enabled {
		return PluginToggleResult{ID: id, Enabled: enabled, Version: currentVersion}, nil
	}

	candidateDisabled := maps.Clone(state.Disabled)
	if enabled {
		delete(candidateDisabled, id)
		candidate := &Catalog{Skills: map[string]Skill{}, Hooks: map[string][]Hook{}}
		if err := candidate.loadDefinitionsWithDisabled(dir, candidateDisabled); err != nil {
			return PluginToggleResult{}, fmt.Errorf("%w: %s", ErrInvalidCatalog, sanitizePluginError(err))
		}
	} else {
		candidateDisabled[id] = true
	}
	state.Disabled = candidateDisabled

	if err := writePluginStateAtomic(dir, state); err != nil {
		return PluginToggleResult{}, err
	}
	nextVersion, err := GetCatalogVersion(dir)
	if err != nil {
		return PluginToggleResult{}, err
	}
	return PluginToggleResult{ID: id, Enabled: enabled, Version: nextVersion}, nil
}

// UpdatePlugin 按已记录的来源重新获取插件，校验通过后原子替换，任意失败自动回滚。
func UpdatePlugin(ctx context.Context, dir, id, expectedVersion string) (PluginUpdateResult, error) {
	if id == "" || strings.HasPrefix(id, ".") || strings.ContainsAny(id, "/\\") {
		return PluginUpdateResult{}, ErrPluginNotFound
	}
	pluginsDir := filepath.Join(dir, "plugins")
	target := filepath.Join(pluginsDir, id)

	// 先在锁下读取来源和版本，避免网络拉取期间长期占用目录写锁。
	unlockRead, err := lockConfigDirectoryShared(dir)
	if err != nil {
		return PluginUpdateResult{}, err
	}
	info, statErr := os.Stat(target)
	if errors.Is(statErr, fs.ErrNotExist) || (statErr == nil && !info.IsDir()) {
		unlockRead()
		return PluginUpdateResult{}, ErrPluginNotFound
	}
	if statErr != nil {
		unlockRead()
		return PluginUpdateResult{}, statErr
	}
	initialVersion, err := GetCatalogVersion(dir)
	if err != nil {
		unlockRead()
		return PluginUpdateResult{}, err
	}
	if expectedVersion != "" && expectedVersion != initialVersion {
		unlockRead()
		return PluginUpdateResult{}, ErrVersionConflict
	}
	state, err := readPluginState(dir)
	if err != nil {
		unlockRead()
		return PluginUpdateResult{}, err
	}
	src, ok := state.Sources[id]
	if !ok || strings.TrimSpace(src.Location) == "" {
		unlockRead()
		return PluginUpdateResult{}, ErrPluginSourceMissing
	}
	prevManifest, _ := readManifest(target)
	unlockRead()

	stage, err := os.MkdirTemp(pluginsDir, ".update-")
	if err != nil {
		return PluginUpdateResult{}, err
	}
	defer os.RemoveAll(stage)
	realStage, err := filepath.EvalSymlinks(stage)
	if err != nil {
		return PluginUpdateResult{}, err
	}
	dest, nextSrc, err := fetchPluginContent(ctx, stage, realStage, InstallPluginOpt{
		Source:  src.Location,
		Ref:     src.Ref,
		Subpath: src.Subpath,
	})
	if err != nil {
		return PluginUpdateResult{}, err
	}
	nextManifest, err := readManifest(dest)
	if err != nil {
		return PluginUpdateResult{}, err
	}
	if nextManifest.Name != id {
		return PluginUpdateResult{}, fmt.Errorf("%w: updated plugin name %q does not match %q", ErrInvalidCatalog, nextManifest.Name, id)
	}

	unlock, err := lockConfigDirectory(dir)
	if err != nil {
		return PluginUpdateResult{}, err
	}
	defer unlock()
	currentVersion, err := GetCatalogVersion(dir)
	if err != nil {
		return PluginUpdateResult{}, err
	}
	if expectedVersion != "" && expectedVersion != currentVersion {
		return PluginUpdateResult{}, ErrVersionConflict
	}
	if currentVersion != initialVersion {
		return PluginUpdateResult{}, ErrVersionConflict
	}
	latestState, err := readPluginState(dir)
	if err != nil {
		return PluginUpdateResult{}, err
	}
	if _, err := os.Stat(target); errors.Is(err, fs.ErrNotExist) {
		return PluginUpdateResult{}, ErrPluginNotFound
	} else if err != nil {
		return PluginUpdateResult{}, err
	}

	// 校验候选新版本：先单独加载新插件，若当前处于启用态再验证与其他已启用插件无冲突。
	probe := &Catalog{Skills: map[string]Skill{}, Hooks: map[string][]Hook{}}
	if err := probe.loadPlugin(dest, nextManifest); err != nil {
		return PluginUpdateResult{}, fmt.Errorf("%w: %s", ErrInvalidCatalog, sanitizePluginError(err))
	}
	if !latestState.Disabled[id] {
		withoutTarget := maps.Clone(latestState.Disabled)
		withoutTarget[id] = true
		candidate := &Catalog{Skills: map[string]Skill{}, Hooks: map[string][]Hook{}}
		if err := candidate.loadDefinitionsWithDisabled(dir, withoutTarget); err != nil {
			return PluginUpdateResult{}, fmt.Errorf("%w: %s", ErrInvalidCatalog, sanitizePluginError(err))
		}
		if err := candidate.loadPlugin(dest, nextManifest); err != nil {
			return PluginUpdateResult{}, fmt.Errorf("%w: %s", ErrInvalidCatalog, sanitizePluginError(err))
		}
	}

	backup := filepath.Join(stage, "backup")
	if err := os.Rename(target, backup); err != nil {
		return PluginUpdateResult{}, err
	}
	if err := os.Rename(dest, target); err != nil {
		_ = os.Rename(backup, target)
		return PluginUpdateResult{}, err
	}
	nextSrc.InstalledAt = src.InstalledAt
	nextSrc.UpdatedAt = time.Now().UnixMilli()
	latestState.Sources[id] = nextSrc
	if err := writePluginStateAtomic(dir, latestState); err != nil {
		_ = os.RemoveAll(target)
		_ = os.Rename(backup, target)
		return PluginUpdateResult{}, err
	}
	nextVersion, err := GetCatalogVersion(dir)
	if err != nil {
		return PluginUpdateResult{}, err
	}
	updated := src.Commit == "" || nextSrc.Commit == "" || src.Commit != nextSrc.Commit || prevManifest.Version != nextManifest.Version
	return PluginUpdateResult{
		ID:              id,
		PreviousVersion: prevManifest.Version,
		Version:         nextManifest.Version,
		PreviousCommit:  src.Commit,
		Commit:          nextSrc.Commit,
		Updated:         updated,
		CatalogVersion:  nextVersion,
	}, nil
}

// UninstallPlugin 移除已安装插件目录及其停用/来源记录，写入状态失败时回滚目录。
func UninstallPlugin(dir, id, expectedVersion string) (string, error) {
	if id == "" || strings.HasPrefix(id, ".") || strings.ContainsAny(id, "/\\") {
		return "", ErrPluginNotFound
	}
	unlock, err := lockConfigDirectory(dir)
	if err != nil {
		return "", err
	}
	defer unlock()

	pluginsDir := filepath.Join(dir, "plugins")
	target := filepath.Join(pluginsDir, id)
	info, err := os.Stat(target)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return "", ErrPluginNotFound
	}
	if err != nil {
		return "", err
	}
	currentVersion, err := GetCatalogVersion(dir)
	if err != nil {
		return "", err
	}
	if expectedVersion != "" && expectedVersion != currentVersion {
		return "", ErrVersionConflict
	}
	state, err := readPluginState(dir)
	if err != nil {
		return "", err
	}

	stage, err := os.MkdirTemp(pluginsDir, ".uninstall-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	backup := filepath.Join(stage, "backup")
	if err := os.Rename(target, backup); err != nil {
		return "", err
	}
	delete(state.Disabled, id)
	delete(state.Sources, id)
	if err := writePluginStateAtomic(dir, state); err != nil {
		_ = os.Rename(backup, target)
		return "", err
	}
	return GetCatalogVersion(dir)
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
