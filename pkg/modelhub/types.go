// Package modelhub 提供 Aura 内置的多公司模型接入中心、预设目录、模型探测与自动容灾路由能力。
package modelhub

import "context"

// ==================== 协议与公司预设契约 ====================

// Protocol 标识模型供应商使用的上游 API 协议类型。
type Protocol string

const (
	ProtocolOpenAI    Protocol = "openai"
	ProtocolAnthropic Protocol = "anthropic"
	ProtocolGemini    Protocol = "gemini"
)

// EndpointOption 描述同一家供应商的可选接入地址（如国内站、国际站、Coding Plan 或本机网关）。
type EndpointOption struct {
	Label   string `json:"label"`
	BaseURL string `json:"base_url"`
}

// CompanyPreset 描述星系中一家 AI 公司的预设信息与默认轨道参数。
type CompanyPreset struct {
	// ModelTiers 仅用于为已配置模型排列容灾顺序。
	ModelTiers     map[string]string `json:"model_tiers,omitempty"`
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Company        string            `json:"company"`
	Tagline        string            `json:"tagline"`
	OrbitIndex     int               `json:"orbit_index"`
	BrandColor     string            `json:"brand_color"`
	Protocol       Protocol          `json:"protocol"`
	DefaultBaseURL string            `json:"default_base_url"`
	AltEndpoints   []EndpointOption  `json:"alt_endpoints,omitempty"`
	KeyOptional    bool              `json:"key_optional,omitempty"`
	KeyPlaceholder string            `json:"key_placeholder"`
}

// ==================== 供应商持久化与脱敏视图 ====================

// ProviderConfig 表示持久化到本地的单个模型供应商配置（含密钥，不直接对外返回）。
type ProviderConfig struct {
	InputLimits   map[string]int `json:"input_limits,omitempty"`
	ID            string         `json:"id"`
	PresetID      string         `json:"preset_id"`
	Name          string         `json:"name"`
	Protocol      Protocol       `json:"protocol"`
	BaseURL       string         `json:"base_url"`
	APIKey        string         `json:"api_key,omitempty"`
	Models        []string       `json:"models,omitempty"`
	DefaultModel  string         `json:"default_model,omitempty"`
	Enabled       bool           `json:"enabled"`
	LastStatus    string         `json:"last_status,omitempty"`
	LastLatencyMs int64          `json:"last_latency_ms,omitempty"`
	UpdatedAt     int64          `json:"updated_at,omitempty"`
}

// ProviderView 是面向前端的安全供应商视图，绝不暴露明文 APIKey。
type ProviderView struct {
	InputLimits   map[string]int `json:"input_limits,omitempty"`
	ID            string         `json:"id"`
	PresetID      string         `json:"preset_id"`
	Name          string         `json:"name"`
	Protocol      Protocol       `json:"protocol"`
	BaseURL       string         `json:"base_url"`
	HasKey        bool           `json:"has_key"`
	KeyHint       string         `json:"key_hint,omitempty"`
	Models        []string       `json:"models,omitempty"`
	DefaultModel  string         `json:"default_model,omitempty"`
	Enabled       bool           `json:"enabled"`
	LastStatus    string         `json:"last_status,omitempty"`
	LastLatencyMs int64          `json:"last_latency_ms,omitempty"`
	UpdatedAt     int64          `json:"updated_at,omitempty"`

	SupportsClaude bool `json:"supports_claude"`
}

// ==================== 容灾路由与激活选择 ====================

// RouteTarget 表示容灾路由链中的一个候选模型节点。
type RouteTarget struct {
	ProviderID string `json:"provider_id"`
	Model      string `json:"model"`
}

// DevelopmentModels 固定一次开发任务的两个来源，空目标表示沿用对应引擎自身配置。
type DevelopmentModels struct {
	Codex  RouteTarget `json:"codex"`
	Claude RouteTarget `json:"claude"`
}

// RouteGroup 定义一组按顺序自动容灾的候选模型链。
type RouteGroup struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Strategy    string        `json:"strategy"` // failover | budget_first
	Targets     []RouteTarget `json:"targets"`
}

// ActiveMode 表示当前 Aura 运行时使用的模型来源模式。
type ActiveMode string

const (
	ActiveModeStartup  ActiveMode = "startup"
	ActiveModeProvider ActiveMode = "provider"
	ActiveModeRoute    ActiveMode = "route"
)

// ActiveSelection 表示当前已激活的模型或容灾路由组。
type ActiveSelection struct {
	Mode       ActiveMode `json:"mode"`
	ProviderID string     `json:"provider_id,omitempty"`
	Model      string     `json:"model,omitempty"`
	RouteID    string     `json:"route_id,omitempty"`
}

// LastRoutingState 记录最近一次实际完成请求的供应商与是否触发容灾，供界面展示实时状态。
type LastRoutingState struct {
	ProviderID   string `json:"provider_id,omitempty"`
	PresetID     string `json:"preset_id,omitempty"`
	Model        string `json:"model,omitempty"`
	UsedFallback bool   `json:"used_fallback,omitempty"`
	Attempts     int    `json:"attempts,omitempty"`
	UpdatedAt    int64  `json:"updated_at,omitempty"`
}

// HubSnapshot 汇总前端星系与管理面板所需的完整模型中心状态。
type HubSnapshot struct {
	Development     DevelopmentModels `json:"development"`
	StartupModelID  string            `json:"startup_model_id,omitempty"`
	Presets         []CompanyPreset   `json:"presets"`
	Providers       []ProviderView    `json:"providers"`
	Routes          []RouteGroup      `json:"routes"`
	Active          ActiveSelection   `json:"active"`
	ActiveLabel     string            `json:"active_label"`
	ActivePresetID  string            `json:"active_preset_id,omitempty"`
	StartupLabel    string            `json:"startup_label"`
	TotalModels     int               `json:"total_models"`
	ConfiguredCount int               `json:"configured_count"`
	LastRouting     LastRoutingState  `json:"last_routing,omitempty"`
}

// ==================== 探测与连通性测试请求 ====================

// DiscoverRequest 用于拉取模型目录或测试单供应商连通性；未填 api_key 时可自动沿用已保存供应商密钥。
type DiscoverRequest struct {
	ProviderID string   `json:"provider_id,omitempty"`
	PresetID   string   `json:"preset_id,omitempty"`
	Protocol   Protocol `json:"protocol"`
	BaseURL    string   `json:"base_url"`
	APIKey     string   `json:"api_key,omitempty"`
	Model      string   `json:"model,omitempty"`
}

// DiscoverResult 返回实时探测到的模型 ID 列表与耗时。
type DiscoverResult struct {
	InputLimits map[string]int `json:"input_limits,omitempty"`
	BaseURL     string         `json:"base_url"`
	Models      []string       `json:"models"`
	LatencyMs   int64          `json:"latency_ms"`
}

// TestResult 返回连通性测试的详细结果。
type TestResult struct {
	OK         bool   `json:"ok"`
	LatencyMs  int64  `json:"latency_ms"`
	ModelCount int    `json:"model_count,omitempty"`
	Message    string `json:"message"`
}

// ==================== 本机 Magpie 网关 ====================

type MagpieAction int

const (
	MagpieInspect MagpieAction = iota
	MagpieConnect
	MagpiePrepare
	MagpieStop
	magpieRestore
	magpieRefresh
)

type MagpieStatus struct {
	Paused     bool   `json:"paused,omitempty"`
	Online     bool   `json:"online"`
	Managed    bool   `json:"managed"`
	Bundled    bool   `json:"bundled"`
	Version    string `json:"version,omitempty"`
	ProviderID string `json:"provider_id,omitempty"`
	UpdatedAt  int64  `json:"updated_at,omitempty"`
	ModelCount int    `json:"model_count"`
	Empty      bool   `json:"empty,omitempty"`
}

// magpieRequest 由本机管理接口在用户查看、连接或停止网关时发送。
type magpieRequest struct {
	ctx    context.Context
	action MagpieAction
	reply  chan magpieResponse
}

type magpieResponse struct {
	status MagpieStatus
	err    error
}
