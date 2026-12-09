// Package extension 读取本机用户安装的插件及原生 Agent 的扩展配置。
package extension

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Catalog 是一轮执行可见的技能、生命周期命令与 MCP 服务。
type Catalog struct {
	Version string
	Skills  map[string]Skill
	Hooks   map[string][]Hook
	Servers []MCPServer
	Plugins []PluginInfo
}

var validName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
var validServerID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
var exactMatcher = regexp.MustCompile(`^[A-Za-z0-9_-]+(\|[A-Za-z0-9_-]+)*$`)

// GetDirectory 返回 Aura 用户级扩展配置目录。
func GetDirectory() (string, error) {
	if path := os.Getenv("AURA_CONFIG_DIR"); path != "" {
		return filepath.Abs(path)
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "Aura"), nil
}

func readYAML(path string, dst any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("%s: expected one YAML document", path)
	}
	return nil
}

func entries(dir string) ([]os.DirEntry, error) {
	files, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return files, err
}

// LoadCatalog 按项目、用户和插件来源收集技能，仅从用户配置目录加载可执行扩展。
func LoadCatalog(dir, workspace, home string) (*Catalog, error) {
	unlock, err := lockConfigDirectoryShared(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	version, err := GetCatalogVersion(dir)
	if err != nil {
		return nil, err
	}
	disabled, err := readDisabledPlugins(dir)
	if err != nil {
		return nil, err
	}
	return loadCatalogWithDisabled(dir, workspace, home, version, disabled)
}

func loadCatalogWithDisabled(dir, workspace, home, version string, disabled map[string]bool) (*Catalog, error) {
	c := &Catalog{Version: version, Skills: map[string]Skill{}, Hooks: map[string][]Hook{}, Plugins: []PluginInfo{}}
	for _, sub := range []string{".agents", ".claude"} {
		if err := c.loadSkills(filepath.Join(workspace, sub, "skills"), "", true); err != nil {
			return nil, err
		}
	}
	for _, path := range []string{filepath.Join(dir, "skills"), filepath.Join(home, ".agents", "skills"), filepath.Join(home, ".claude", "skills")} {
		if err := c.loadSkills(path, "", false); err != nil {
			return nil, err
		}
	}
	if err := c.loadDefinitionsWithDisabled(dir, disabled); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Catalog) loadDefinitions(dir string) error {
	disabled, err := readDisabledPlugins(dir)
	if err != nil {
		return err
	}
	return c.loadDefinitionsWithDisabled(dir, disabled)
}

func (c *Catalog) loadDefinitionsWithDisabled(dir string, disabled map[string]bool) error {
	for _, sub := range []string{"hooks", "mcp_servers", "plugins"} {
		files, err := entries(filepath.Join(dir, sub))
		if err != nil {
			return err
		}
		for _, entry := range files {
			if strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			path := filepath.Join(dir, sub, entry.Name())
			if sub == "plugins" {
				if !entry.IsDir() {
					continue
				}
				if disabled[entry.Name()] {
					continue
				}
				manifest, err := readManifest(path)
				if err != nil {
					return err
				}
				if manifest.Name != entry.Name() {
					return fmt.Errorf("plugin %q must match directory %s", manifest.Name, path)
				}
				if err = c.loadPlugin(path, manifest); err != nil {
					return fmt.Errorf("%s: %w", path, err)
				}
				continue
			}
			if entry.IsDir() || (filepath.Ext(path) != ".yaml" && filepath.Ext(path) != ".yml") {
				continue
			}
			if sub == "hooks" {
				var file struct{ Hooks map[string][]hookGroup }
				if err := readYAML(path, &file); err != nil {
					return err
				}
				if err := c.addHooks(file.Hooks, filepath.Dir(path), "", entry.Name()); err != nil {
					return fmt.Errorf("%s: %w", path, err)
				}
			} else {
				var server MCPServer
				if err := readYAML(path, &server); err != nil {
					return err
				}
				if err := c.addServer(server); err != nil {
					return fmt.Errorf("%s: %w", path, err)
				}
			}
		}
	}
	return nil
}

func (c *Catalog) addHooks(groups map[string][]hookGroup, dir, plugin, source string) error {
	for event, list := range groups {
		switch event {
		case "SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop":
		default:
			return fmt.Errorf("unsupported hook event %q", event)
		}
		for _, group := range list {
			pattern := group.Matcher
			if exactMatcher.MatchString(pattern) {
				names := strings.Split(pattern, "|")
				aliases := map[string]string{"Bash": "bash", "Read": "read_file", "Write": "write_file"}
				for _, name := range names {
					if alias := aliases[name]; alias != "" {
						names = append(names, alias)
					}
				}
				pattern = "^(" + strings.Join(names, "|") + ")$"
			}
			var matcher *regexp.Regexp
			if pattern != "" && pattern != "*" {
				var err error
				matcher, err = regexp.Compile(pattern)
				if err != nil {
					return err
				}
			}
			for _, h := range group.Hooks {
				if h.Type != "command" || (h.Script == "") == (h.Command == "") || (h.Script == "" && len(h.Args) > 0) {
					return fmt.Errorf("invalid %s hook command or script", event)
				}
				if h.OnFailure != "" && event != "UserPromptSubmit" && event != "PreToolUse" {
					return fmt.Errorf("%s does not support on_failure", event)
				}
				if h.Timeout < 0 || (h.OnFailure != "" && h.OnFailure != "allow" && h.OnFailure != "block") {
					return fmt.Errorf("invalid %s hook timeout or on_failure", event)
				}
				if h.Script != "" {
					if plugin != "" && !filepath.IsLocal(h.Script) {
						return fmt.Errorf("plugin script must be inside plugin directory")
					}
					if !filepath.IsAbs(h.Script) {
						h.Script = filepath.Join(dir, h.Script)
					}
					if info, err := os.Stat(h.Script); err != nil || !info.Mode().IsRegular() {
						return fmt.Errorf("missing hook script %s", h.Script)
					}
				}
				h.Pattern = group.Matcher
				h.Source = source
				h.Matcher = matcher
				h.PluginRoot = plugin
				c.Hooks[event] = append(c.Hooks[event], h)
			}
		}
	}
	return nil
}

func (c *Catalog) addServer(s MCPServer) error {
	if !validServerID.MatchString(s.ID) || strings.Contains(s.ID, "__") || s.StartupTimeoutSeconds < 0 || s.ToolTimeoutSeconds < 0 {
		return fmt.Errorf("invalid MCP id or timeout: %q", s.ID)
	}
	switch s.Type {
	case "stdio":
		if strings.TrimSpace(s.Command) == "" || s.URL != "" || len(s.Headers) > 0 {
			return fmt.Errorf("stdio MCP %s needs a command", s.ID)
		}
	case "http", "sse":
		u, err := url.Parse(s.URL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || s.Command != "" || len(s.Args) > 0 || len(s.Env) > 0 {
			return fmt.Errorf("invalid MCP URL for %s", s.ID)
		}
	default:
		return fmt.Errorf("unknown MCP type %q", s.Type)
	}
	for _, old := range c.Servers {
		if old.ID == s.ID {
			if old.Plugin == "" && s.Plugin != "" {
				return nil
			}
			return fmt.Errorf("duplicate MCP server %q", s.ID)
		}
	}
	c.Servers = append(c.Servers, s)
	return nil
}

func (c *Catalog) loadPlugin(dir string, m pluginManifest) error {
	c.Plugins = append(c.Plugins, PluginInfo{Name: m.Name, Version: m.Version, Description: m.Description})
	for _, skills := range append([]string{cmp.Or(m.Skills, "skills")}, m.SkillDirs...) {
		if !filepath.IsLocal(skills) {
			return errors.New("skills must be inside plugin directory")
		}
		if err := c.loadSkills(filepath.Join(dir, skills), m.Name+":", false); err != nil {
			return err
		}
	}
	if err := c.addHooks(m.Hooks, dir, dir, m.Name); err != nil {
		return err
	}
	replace := strings.NewReplacer("${AURA_PLUGIN_ROOT}", dir, "${OPENVAALA_PLUGIN_ROOT}", dir)
	for _, s := range m.Servers {
		s.Plugin = m.Name
		if s.Type == "stdio" {
			s.Command = replace.Replace(s.Command)
			for i, arg := range s.Args {
				s.Args[i] = replace.Replace(arg)
			}
			if s.Env == nil {
				s.Env = map[string]string{}
			}
			for k, v := range s.Env {
				s.Env[k] = replace.Replace(v)
			}
			s.Env["AURA_PLUGIN_ROOT"] = dir
			s.Env["OPENVAALA_PLUGIN_ROOT"] = dir
		}
		if err := c.addServer(s); err != nil {
			return err
		}
	}
	return nil
}
