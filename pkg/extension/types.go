package extension

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

var (
	// ErrPluginNotFound 表示目标插件未安装在用户插件目录中。
	ErrPluginNotFound = errors.New("plugin not found")
	// ErrPluginSourceMissing 表示插件缺少来源记录，无法自动更新。
	ErrPluginSourceMissing = errors.New("plugin source metadata is missing")
	// ErrVersionConflict 表示客户端提交的扩展目录版本已过期。
	ErrVersionConflict = errors.New("extension catalog version conflict")
	// ErrInvalidCatalog 表示候选扩展目录未通过校验。
	ErrInvalidCatalog = errors.New("candidate extension catalog is invalid")
)

// ==================== Skill 目录项 ====================

type Skill struct {
	Name, Description, Path string
	Project                 bool
}

// ==================== Hook 配置 ====================

type Hook struct {
	Type       string
	Command    string
	Script     string
	Args       []string
	Timeout    int
	OnFailure  string         `yaml:"on_failure"`
	Pattern    string         `yaml:"-"`
	Source     string         `yaml:"-"`
	Matcher    *regexp.Regexp `yaml:"-"`
	PluginRoot string         `yaml:"-"`
}

type hookGroup struct {
	Matcher string
	Hooks   []Hook
}

// ==================== MCP 服务配置 ====================

type MCPServer struct {
	Plugin                string `yaml:"-"`
	ID                    string
	Type                  string
	Command               string
	Args                  []string
	Env                   map[string]string
	URL                   string
	Headers               map[string]string
	Tools                 []string
	Required              bool
	Disabled              bool
	StartupTimeoutSeconds int `yaml:"startup_timeout_seconds"`
	ToolTimeoutSeconds    int `yaml:"tool_timeout_seconds"`
}

// ConfigHash 返回当前有效 MCP 服务配置的摘要指纹，不含任何原始凭据或命令。
func (s MCPServer) ConfigHash() string {
	h := sha256.New()
	writeField := func(k, v string) {
		fmt.Fprintf(h, "%s=%d:%s\n", k, len(v), v)
	}
	writeField("id", s.ID)
	writeField("plugin", s.Plugin)
	writeField("type", s.Type)
	writeField("command", s.Command)
	writeField("args", strings.Join(s.Args, "\x00"))
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		writeField("env."+k, s.Env[k])
	}
	writeField("url", s.URL)
	for _, k := range slices.Sorted(maps.Keys(s.Headers)) {
		writeField("hdr."+k, s.Headers[k])
	}
	tools := slices.Clone(s.Tools)
	slices.Sort(tools)
	writeField("tools", strings.Join(tools, "\x00"))
	fmt.Fprintf(h, "req=%t;dis=%t;st=%d;tt=%d\n", s.Required, s.Disabled, s.StartupTimeoutSeconds, s.ToolTimeoutSeconds)
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// ==================== 插件描述 ====================

// PluginInfo 是原生扩展目录中已加载的插件信息。
type PluginInfo struct {
	Name        string `json:"name"`
	Version     string `json:"version,omitempty"`
	Description string `json:"description,omitempty"`
}

// PluginSource 记录已安装插件的来源类型、引用与提交指纹，供可回滚更新使用。
type PluginSource struct {
	Type        string `json:"type"`
	Location    string `json:"location,omitempty"`
	Ref         string `json:"ref,omitempty"`
	Subpath     string `json:"subpath,omitempty"`
	Commit      string `json:"commit,omitempty"`
	InstalledAt int64  `json:"installed_at,omitempty"`
	UpdatedAt   int64  `json:"updated_at,omitempty"`
}

// InstallPluginOpt 描述插件安装源及可选的 Git 引用和子路径。
type InstallPluginOpt struct {
	Source  string
	Ref     string
	Subpath string
}

// PluginUpdateResult 描述一次插件更新前后的版本、提交与最新目录版本。
type PluginUpdateResult struct {
	ID              string `json:"id"`
	PreviousVersion string `json:"previous_version,omitempty"`
	Version         string `json:"version,omitempty"`
	PreviousCommit  string `json:"previous_commit,omitempty"`
	Commit          string `json:"commit,omitempty"`
	Updated         bool   `json:"updated"`
	CatalogVersion  string `json:"catalog_version"`
}

// InstalledPlugin 描述已安装插件的独立清单视图，包含状态、错误、来源与所含能力摘要。
type InstalledPlugin struct {
	ID                string        `json:"id"`
	Name              string        `json:"name"`
	Version           string        `json:"version,omitempty"`
	Description       string        `json:"description,omitempty"`
	Enabled           bool          `json:"enabled"`
	Status            string        `json:"status"`
	Error             string        `json:"error,omitempty"`
	Source            *PluginSource `json:"source,omitempty"`
	Skills            []string      `json:"skills,omitempty"`
	Hooks             []string      `json:"hooks,omitempty"`
	Servers           []string      `json:"servers,omitempty"`
	OverriddenServers []string      `json:"overridden_servers,omitempty"`
}

// PluginToggleResult 表示插件启停完成后的生效状态与最新目录版本。
type PluginToggleResult struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	Version string `json:"version"`
}

// CatalogSnapshot 在同一读锁下原子捕获目录版本、安装清单与有效扩展目录。
type CatalogSnapshot struct {
	Version string
	Plugins []InstalledPlugin
	Catalog *Catalog
	Err     error
}

type pluginManifest struct {
	Name        string
	Version     string
	Description string
	SkillDirs   []string `yaml:"-"`
	Skills      string
	Hooks       map[string][]hookGroup
	Servers     []MCPServer `yaml:"mcp_servers"`
}
