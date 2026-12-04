package extension

import "regexp"

// ==================== Skill 目录项 ====================

type Skill struct{ Name, Description, Path string }

// ==================== Hook 配置 ====================

type Hook struct {
	Type       string
	Command    string
	Script     string
	Args       []string
	Timeout    int
	OnFailure  string         `yaml:"on_failure"`
	Matcher    *regexp.Regexp `yaml:"-"`
	PluginRoot string         `yaml:"-"`
}

type hookGroup struct {
	Matcher string
	Hooks   []Hook
}

// ==================== MCP 服务配置 ====================

type MCPServer struct {
	fromPlugin            bool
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

// ==================== 插件描述 ====================

type pluginManifest struct {
	Name        string
	Version     string
	Description string
	SkillDirs   []string `yaml:"-"`
	Skills      string
	Hooks       map[string][]hookGroup
	Servers     []MCPServer `yaml:"mcp_servers"`
}
