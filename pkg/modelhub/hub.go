package modelhub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
)

// ==================== 公开接口与配置 ====================

// ModelHub 管理 Aura 的多供应商模型池、实时目录探测、自动容灾路由与运行时激活切换。
type ModelHub interface {
	// GetProviderForModel 仅在服务端解析会话绑定的供应商和模型。
	GetProviderForModel(target RouteTarget) (ProviderConfig, error)
	// GetConversationModel 在一个配置快照内选择模型及其已知输入上限。
	GetConversationModel(target *RouteTarget) (agent.ModelClient, int, error)
	// GetInputTokenLimit 返回该配置已知的输入上限，未知时返回零。
	GetInputTokenLimit(target *RouteTarget) int
	agent.ModelClient
	// GetTurnModel 为新启动的 Turn 固定一份不可变模型客户端（单模型或容灾路由链）。
	GetTurnModel() agent.ModelClient
	// GetSnapshot 返回脱敏后的模型星系与路由完整状态快照。
	GetSnapshot() HubSnapshot
	// UpsertProvider 新增或更新一个模型供应商配置并持久化到本地。
	UpsertProvider(cfg ProviderConfig) (ProviderView, error)
	// DeleteProvider 删除指定模型供应商，并同步清理失效路由与激活状态。
	DeleteProvider(id string) error
	// UpsertRoute 新增或更新一个自动容灾路由组。
	UpsertRoute(group RouteGroup) (RouteGroup, error)
	// DeleteRoute 删除指定容灾路由组。
	DeleteRoute(id string) error
	// SetActive 切换当前激活的模型来源（启动配置、单供应商模型或容灾路由组）。
	SetActive(sel ActiveSelection) (HubSnapshot, error)
	// DiscoverModels 从上游供应商接口实时拉取可用模型列表。
	DiscoverModels(ctx context.Context, req DiscoverRequest) (DiscoverResult, error)
	// TestProvider 检测上游供应商地址与凭据的连通性并返回耗时。
	TestProvider(ctx context.Context, req DiscoverRequest) (TestResult, error)
}

// ModelHubOpt 是创建 ModelHub 所需的只读配置。
type ModelHubOpt struct {
	StorePath      string
	StartupModel   agent.ModelClient
	StartupLabel   string
	StartupModelID string
	ProbeTimeout   time.Duration
}

// NewModelHubOpt 构造 ModelHub 配置。
func NewModelHubOpt(storePath string, startupModel agent.ModelClient, startupLabel string) ModelHubOpt {
	return ModelHubOpt{
		StorePath:    storePath,
		StartupModel: startupModel,
		StartupLabel: startupLabel,
		ProbeTimeout: 10 * time.Second,
	}
}

type persistedHubState struct {
	Providers []ProviderConfig `json:"providers"`
	Routes    []RouteGroup     `json:"routes"`
	Active    ActiveSelection  `json:"active"`
}

type modelHubImpl struct {
	opt ModelHubOpt

	mu          sync.RWMutex
	providers   []ProviderConfig
	routes      []RouteGroup
	active      ActiveSelection
	turnClient  agent.ModelClient
	lastRouting LastRoutingState
}

// NewModelHub 加载本地配置并创建 ModelHub 实例。
func NewModelHub(opt ModelHubOpt) (ModelHub, error) {
	if opt.StartupModel == nil {
		return nil, errors.New("startup model is required")
	}
	if strings.TrimSpace(opt.StorePath) == "" {
		return nil, errors.New("store path is required")
	}
	if strings.TrimSpace(opt.StartupLabel) == "" {
		opt.StartupLabel = "启动默认模式"
	}
	if opt.ProbeTimeout <= 0 {
		opt.ProbeTimeout = 10 * time.Second
	}

	h := &modelHubImpl{
		opt:        opt,
		active:     ActiveSelection{Mode: ActiveModeStartup},
		turnClient: opt.StartupModel,
	}

	data, err := os.ReadFile(opt.StorePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return h, nil
		}
		return nil, err
	}

	var state persistedHubState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parse model hub config: %w", err)
	}
	h.providers = state.Providers
	h.routes = state.Routes
	if state.Active.Mode != "" {
		h.active = state.Active
	}
	if client, err := h.buildActiveClientLocked(); err == nil {
		h.turnClient = client
	} else {
		// 磁盘状态若因外部编辑失效，回退到启动默认模型以保证服务可正常启动。
		h.active = ActiveSelection{Mode: ActiveModeStartup}
		h.turnClient = opt.StartupModel
	}
	return h, nil
}

// ==================== ModelClient 与 Turn 绑定 ====================

func (h *modelHubImpl) GetTurnModel() agent.ModelClient {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.turnClient
}

var _ agent.StreamingModelClient = (*modelHubImpl)(nil)

func (h *modelHubImpl) Complete(ctx context.Context, req agent.ModelRequest) (agent.ModelResponse, error) {
	return h.GetTurnModel().Complete(ctx, req)
}

func (h *modelHubImpl) StreamComplete(ctx context.Context, req agent.ModelRequest, onDelta func(delta agent.StreamDelta)) (agent.ModelResponse, error) {
	client := h.GetTurnModel()
	if streamer, ok := client.(agent.StreamingModelClient); ok {
		return streamer.StreamComplete(ctx, req, onDelta)
	}
	resp, err := client.Complete(ctx, req)
	if err == nil && onDelta != nil {
		if resp.Reasoning != "" {
			onDelta(agent.StreamDelta{Kind: defs.DeltaKindReasoning, Text: resp.Reasoning})
		}
		if resp.Text != "" {
			onDelta(agent.StreamDelta{Kind: defs.DeltaKindText, Text: resp.Text})
		}
	}
	return resp, err
}

// ==================== 快照与 CRUD 操作 ====================

func (h *modelHubImpl) GetSnapshot() HubSnapshot {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.snapshotLocked()
}

func (h *modelHubImpl) UpsertProvider(cfg ProviderConfig) (ProviderView, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	normalized, err := h.normalizeProviderLocked(cfg)
	if err != nil {
		return ProviderView{}, err
	}

	idx := h.findProviderIndexLocked(normalized.ID)
	prevProviders := append([]ProviderConfig(nil), h.providers...)
	if idx >= 0 {
		h.providers[idx] = normalized
	} else {
		h.providers = append(h.providers, normalized)
	}

	nextClient, err := h.buildActiveClientLocked()
	if err != nil {
		h.providers = prevProviders
		return ProviderView{}, err
	}
	if err := h.persistLocked(); err != nil {
		h.providers = prevProviders
		return ProviderView{}, err
	}
	h.turnClient = nextClient
	return sanitizeProvider(normalized), nil
}

func (h *modelHubImpl) DeleteProvider(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	idx := h.findProviderIndexLocked(id)
	if idx < 0 {
		return fmt.Errorf("provider %q not found", id)
	}

	prevProviders := append([]ProviderConfig(nil), h.providers...)
	prevRoutes := cloneRoutes(h.routes)
	prevActive := h.active

	h.providers = append(h.providers[:idx], h.providers[idx+1:]...)

	// 同步清理路由组中指向已删供应商的候选目标。
	keptRoutes := make([]RouteGroup, 0, len(h.routes))
	for _, rt := range h.routes {
		filtered := make([]RouteTarget, 0, len(rt.Targets))
		for _, t := range rt.Targets {
			if t.ProviderID != id {
				filtered = append(filtered, t)
			}
		}
		if len(filtered) > 0 {
			rt.Targets = filtered
			keptRoutes = append(keptRoutes, rt)
		} else if h.active.Mode == ActiveModeRoute && h.active.RouteID == rt.ID {
			h.active = ActiveSelection{Mode: ActiveModeStartup}
		}
	}
	h.routes = keptRoutes

	if h.active.Mode == ActiveModeProvider && h.active.ProviderID == id {
		h.active = ActiveSelection{Mode: ActiveModeStartup}
	}

	nextClient, err := h.buildActiveClientLocked()
	if err != nil {
		h.active = ActiveSelection{Mode: ActiveModeStartup}
		nextClient = h.opt.StartupModel
	}
	if err := h.persistLocked(); err != nil {
		h.providers = prevProviders
		h.routes = prevRoutes
		h.active = prevActive
		return err
	}
	h.turnClient = nextClient
	return nil
}

func (h *modelHubImpl) UpsertRoute(group RouteGroup) (RouteGroup, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	group.ID = strings.TrimSpace(group.ID)
	group.Name = strings.TrimSpace(group.Name)
	group.Description = strings.TrimSpace(group.Description)
	if group.ID == "" {
		return RouteGroup{}, errors.New("route id is required")
	}
	if group.Name == "" {
		group.Name = group.ID
	}
	if group.Strategy == "" {
		group.Strategy = "failover"
	}
	if len(group.Targets) == 0 {
		return RouteGroup{}, errors.New("路由组至少需要一个候选模型")
	}

	cleaned := make([]RouteTarget, 0, len(group.Targets))
	for _, t := range group.Targets {
		pid := strings.TrimSpace(t.ProviderID)
		model := strings.TrimSpace(t.Model)
		if pid == "" || model == "" {
			return RouteGroup{}, errors.New("路由节点必须指定供应商与模型 ID")
		}
		if h.findProviderIndexLocked(pid) < 0 {
			return RouteGroup{}, fmt.Errorf("供应商 %q 不存在", pid)
		}
		cleaned = append(cleaned, RouteTarget{ProviderID: pid, Model: model})
	}
	group.Targets = cleaned

	prevRoutes := cloneRoutes(h.routes)
	idx := h.findRouteIndexLocked(group.ID)
	if idx >= 0 {
		h.routes[idx] = group
	} else {
		h.routes = append(h.routes, group)
	}

	nextClient, err := h.buildActiveClientLocked()
	if err != nil {
		h.routes = prevRoutes
		return RouteGroup{}, err
	}
	if err := h.persistLocked(); err != nil {
		h.routes = prevRoutes
		return RouteGroup{}, err
	}
	h.turnClient = nextClient
	return group, nil
}

func (h *modelHubImpl) DeleteRoute(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	idx := h.findRouteIndexLocked(id)
	if idx < 0 {
		return fmt.Errorf("route %q not found", id)
	}

	prevRoutes := cloneRoutes(h.routes)
	prevActive := h.active

	h.routes = append(h.routes[:idx], h.routes[idx+1:]...)
	if h.active.Mode == ActiveModeRoute && h.active.RouteID == id {
		h.active = ActiveSelection{Mode: ActiveModeStartup}
	}

	nextClient, err := h.buildActiveClientLocked()
	if err != nil {
		h.active = ActiveSelection{Mode: ActiveModeStartup}
		nextClient = h.opt.StartupModel
	}
	if err := h.persistLocked(); err != nil {
		h.routes = prevRoutes
		h.active = prevActive
		return err
	}
	h.turnClient = nextClient
	return nil
}

func (h *modelHubImpl) SetActive(sel ActiveSelection) (HubSnapshot, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	sel.ProviderID = strings.TrimSpace(sel.ProviderID)
	sel.Model = strings.TrimSpace(sel.Model)
	sel.RouteID = strings.TrimSpace(sel.RouteID)
	if sel.Mode == "" {
		sel.Mode = ActiveModeStartup
	}

	prevActive := h.active
	h.active = sel

	nextClient, err := h.buildActiveClientLocked()
	if err != nil {
		h.active = prevActive
		return HubSnapshot{}, err
	}
	if err := h.persistLocked(); err != nil {
		h.active = prevActive
		return HubSnapshot{}, err
	}
	h.turnClient = nextClient
	return h.snapshotLocked(), nil
}

// ==================== 实时模型发现与连通性测试 ====================

func (h *modelHubImpl) DiscoverModels(ctx context.Context, req DiscoverRequest) (DiscoverResult, error) {
	if req.PresetID == "magpie" && req.BaseURL == "" && req.ProviderID == "" {
		baseURL, err := getLocalMagpieURL(ctx, h.opt.ProbeTimeout)
		if err != nil {
			return DiscoverResult{}, err
		}
		req.BaseURL = baseURL
	}
	protocol, baseURL, apiKey, err := h.resolveProbeParams(req)
	if err != nil {
		return DiscoverResult{}, err
	}

	started := time.Now()
	catalog, err := probeUpstreamModels(ctx, h.opt.ProbeTimeout, protocol, baseURL, apiKey)
	latency := time.Since(started).Milliseconds()
	if err != nil {
		h.recordProbeStatus(req.ProviderID, protocol, baseURL, "error", latency, nil)
		return DiscoverResult{}, err
	}
	catalog.BaseURL, catalog.LatencyMs = baseURL, latency
	h.recordProbeStatus(req.ProviderID, protocol, baseURL, "ok", latency, &catalog)
	return catalog, nil
}

func (h *modelHubImpl) TestProvider(ctx context.Context, req DiscoverRequest) (TestResult, error) {
	protocol, baseURL, apiKey, err := h.resolveProbeParams(req)
	if err != nil {
		return TestResult{OK: false, Message: err.Error()}, nil
	}

	started := time.Now()
	catalog, err := probeUpstreamModels(ctx, h.opt.ProbeTimeout, protocol, baseURL, apiKey)
	latency := time.Since(started).Milliseconds()
	if err != nil {
		h.recordProbeStatus(req.ProviderID, protocol, baseURL, "error", latency, nil)
		return TestResult{
			OK:        false,
			LatencyMs: latency,
			Message:   err.Error(),
		}, nil
	}
	catalog.BaseURL, catalog.LatencyMs = baseURL, latency
	h.recordProbeStatus(req.ProviderID, protocol, baseURL, "ok", latency, &catalog)
	return TestResult{
		OK:         true,
		LatencyMs:  latency,
		ModelCount: len(catalog.Models),
		Message:    fmt.Sprintf("连接正常，发现 %d 个可用模型", len(catalog.Models)),
	}, nil
}

func (h *modelHubImpl) resolveProbeParams(req DiscoverRequest) (Protocol, string, string, error) {
	protocol := req.Protocol
	baseURL := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	apiKey := strings.TrimSpace(req.APIKey)

	if pid := strings.TrimSpace(req.ProviderID); pid != "" {
		h.mu.RLock()
		if idx := h.findProviderIndexLocked(pid); idx >= 0 {
			saved := h.providers[idx]
			if protocol == "" {
				protocol = saved.Protocol
			}
			if baseURL == "" {
				baseURL = saved.BaseURL
			}
			// 仅在目标地址与已保存地址一致时沿用已存密钥，避免将密钥发往任意新地址。
			if apiKey == "" && baseURL == saved.BaseURL {
				apiKey = saved.APIKey
			}
		}
		h.mu.RUnlock()
	}

	if protocol == "" {
		if preset, ok := findPreset(req.PresetID); ok {
			protocol = preset.Protocol
		} else {
			protocol = ProtocolOpenAI
		}
	}
	if err := validateEndpointURL(baseURL); err != nil {
		return "", "", "", err
	}
	if req.PresetID == "magpie" && apiKey == "" && isLoopbackURL(baseURL) {
		apiKey = "magpie-aura"
	}
	return protocol, baseURL, apiKey, nil
}

func (h *modelHubImpl) recordProbeStatus(providerID string, protocol Protocol, baseURL, status string, latencyMs int64, discovered *DiscoverResult) {
	if strings.TrimSpace(providerID) == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	idx := h.findProviderIndexLocked(providerID)
	if idx < 0 || h.providers[idx].BaseURL != baseURL || h.providers[idx].Protocol != protocol {
		return
	}
	h.providers[idx].LastStatus = status
	h.providers[idx].LastLatencyMs = latencyMs
	if discovered != nil {
		h.providers[idx].Models = discovered.Models
		h.providers[idx].InputLimits = maps.Clone(discovered.InputLimits)
		if len(discovered.Models) > 0 && h.providers[idx].DefaultModel == "" {
			h.providers[idx].DefaultModel = discovered.Models[0]
		}
	}
	_ = h.persistLocked()
}

// ==================== 内部校验、客户端构造与持久化 ====================

func (h *modelHubImpl) normalizeProviderLocked(cfg ProviderConfig) (ProviderConfig, error) {
	cfg.ID = strings.TrimSpace(cfg.ID)
	cfg.PresetID = strings.TrimSpace(cfg.PresetID)
	cfg.Name = strings.TrimSpace(cfg.Name)
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.DefaultModel = strings.TrimSpace(cfg.DefaultModel)

	if cfg.PresetID == "" {
		cfg.PresetID = "custom"
	}
	preset, hasPreset := findPreset(cfg.PresetID)
	if cfg.ID == "" {
		cfg.ID = cfg.PresetID
	}
	if cfg.Name == "" {
		if hasPreset {
			cfg.Name = preset.Name
		} else {
			cfg.Name = cfg.ID
		}
	}
	if cfg.Protocol == "" {
		if hasPreset {
			cfg.Protocol = preset.Protocol
		} else {
			cfg.Protocol = ProtocolOpenAI
		}
	}
	switch cfg.Protocol {
	case ProtocolOpenAI, ProtocolAnthropic, ProtocolGemini:
	default:
		return ProviderConfig{}, fmt.Errorf("不支持的协议类型: %s", cfg.Protocol)
	}
	if cfg.BaseURL == "" && hasPreset {
		cfg.BaseURL = preset.DefaultBaseURL
	}
	if err := validateEndpointURL(cfg.BaseURL); err != nil {
		return ProviderConfig{}, err
	}

	// 同地址更新时未填密钥则保留已存密钥；若更换地址则必须重新提供密钥。
	if idx := h.findProviderIndexLocked(cfg.ID); idx >= 0 {
		existing := h.providers[idx]
		if cfg.InputLimits == nil && existing.Protocol == cfg.Protocol && existing.BaseURL == cfg.BaseURL {
			cfg.InputLimits = existing.InputLimits
		}
		if cfg.APIKey == "" && cfg.BaseURL == existing.BaseURL {
			cfg.APIKey = existing.APIKey
		}
		if len(cfg.Models) == 0 {
			cfg.Models = append([]string(nil), existing.Models...)
		}
		if cfg.LastStatus == "" {
			cfg.LastStatus = existing.LastStatus
			cfg.LastLatencyMs = existing.LastLatencyMs
		}
	}

	isLocal := isLoopbackURL(cfg.BaseURL)
	keyOptional := isLocal || (hasPreset && preset.KeyOptional)
	if cfg.APIKey == "" && !keyOptional {
		return ProviderConfig{}, errors.New("请填写 API 密钥")
	}

	// 汇总默认模型列表。
	models := dedupeStrings(cfg.Models)
	if cfg.DefaultModel != "" && !containsString(models, cfg.DefaultModel) {
		models = append([]string{cfg.DefaultModel}, models...)
	}
	if cfg.DefaultModel == "" && len(models) > 0 {
		cfg.DefaultModel = models[0]
	}
	cfg.InputLimits = maps.Clone(cfg.InputLimits)
	for id, limit := range cfg.InputLimits {
		if limit <= 0 {
			return ProviderConfig{}, fmt.Errorf("模型 %s 的输入上限须为正数", id)
		}
		if !slices.Contains(models, id) {
			delete(cfg.InputLimits, id)
		}
	}
	cfg.Models = models
	cfg.Enabled = true
	cfg.UpdatedAt = time.Now().UnixMilli()
	return cfg, nil
}

func (h *modelHubImpl) buildActiveClientLocked() (agent.ModelClient, error) {
	switch h.active.Mode {
	case "", ActiveModeStartup:
		return h.opt.StartupModel, nil

	case ActiveModeProvider:
		idx := h.findProviderIndexLocked(h.active.ProviderID)
		if idx < 0 {
			return nil, fmt.Errorf("已选供应商 %q 不存在", h.active.ProviderID)
		}
		p := h.providers[idx]
		modelID := strings.TrimSpace(h.active.Model)
		if modelID == "" {
			modelID = p.DefaultModel
		}
		if modelID == "" {
			return nil, errors.New("请指定要使用的模型 ID")
		}
		client, err := buildProtocolClient(p, modelID)
		if err != nil {
			return nil, err
		}
		return &failoverModelClient{
			candidates: []resolvedRouteCandidate{{
				providerID: p.ID,
				presetID:   p.PresetID,
				model:      modelID,
				client:     client,
			}},
			onSuccess: h.recordLastRouting,
		}, nil

	case ActiveModeRoute:
		idx := h.findRouteIndexLocked(h.active.RouteID)
		if idx < 0 {
			return nil, fmt.Errorf("已选路由组 %q 不存在", h.active.RouteID)
		}
		rt := h.routes[idx]
		candidates := make([]resolvedRouteCandidate, 0, len(rt.Targets))
		for _, target := range rt.Targets {
			pIdx := h.findProviderIndexLocked(target.ProviderID)
			if pIdx < 0 {
				continue
			}
			p := h.providers[pIdx]
			if !p.Enabled {
				continue
			}
			client, err := buildProtocolClient(p, target.Model)
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, resolvedRouteCandidate{
				providerID: p.ID,
				presetID:   p.PresetID,
				model:      target.Model,
				client:     client,
			})
		}
		if len(candidates) == 0 {
			return nil, errors.New("路由组内没有可用的已配置模型")
		}
		return &failoverModelClient{
			candidates: candidates,
			onSuccess:  h.recordLastRouting,
		}, nil

	default:
		return nil, fmt.Errorf("未知激活模式: %s", h.active.Mode)
	}
}

func (h *modelHubImpl) recordLastRouting(state LastRoutingState) {
	h.mu.Lock()
	h.lastRouting = state
	h.mu.Unlock()
}

func (h *modelHubImpl) snapshotLocked() HubSnapshot {
	views := make([]ProviderView, 0, len(h.providers))
	totalModels := 0
	for _, p := range h.providers {
		views = append(views, sanitizeProvider(p))
		totalModels += len(p.Models)
	}

	activeLabel := h.opt.StartupLabel
	activePresetID := ""
	switch h.active.Mode {
	case ActiveModeProvider:
		if idx := h.findProviderIndexLocked(h.active.ProviderID); idx >= 0 {
			p := h.providers[idx]
			modelID := h.active.Model
			if modelID == "" {
				modelID = p.DefaultModel
			}
			activeLabel = p.Name + " · " + modelID
			activePresetID = p.PresetID
		}
	case ActiveModeRoute:
		if idx := h.findRouteIndexLocked(h.active.RouteID); idx >= 0 {
			rt := h.routes[idx]
			activeLabel = "路由 · " + rt.Name
			if len(rt.Targets) > 0 {
				if pIdx := h.findProviderIndexLocked(rt.Targets[0].ProviderID); pIdx >= 0 {
					activePresetID = h.providers[pIdx].PresetID
				}
			}
		}
	}

	return HubSnapshot{
		Presets:         BuiltinPresets(),
		Providers:       views,
		Routes:          cloneRoutes(h.routes),
		Active:          h.active,
		ActiveLabel:     activeLabel,
		ActivePresetID:  activePresetID,
		StartupLabel:    h.opt.StartupLabel,
		StartupModelID:  h.opt.StartupModelID,
		TotalModels:     totalModels,
		ConfiguredCount: len(views),
		LastRouting:     h.lastRouting,
	}
}

func (h *modelHubImpl) persistLocked() error {
	state := persistedHubState{
		Providers: h.providers,
		Routes:    h.routes,
		Active:    h.active,
	}
	dir := filepath.Dir(h.opt.StorePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "model-hub-*.tmp")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	defer os.Remove(tmpName)

	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(state); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, h.opt.StorePath)
}

func (h *modelHubImpl) findProviderIndexLocked(id string) int {
	for i, p := range h.providers {
		if p.ID == id {
			return i
		}
	}
	return -1
}

func (h *modelHubImpl) findRouteIndexLocked(id string) int {
	for i, r := range h.routes {
		if r.ID == id {
			return i
		}
	}
	return -1
}

// ==================== 协议客户端工厂与上游目录探测 ====================

func (h *modelHubImpl) GetProviderForModel(target RouteTarget) (ProviderConfig, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	p, err := h.getProviderForModelLocked(target)
	p.InputLimits = maps.Clone(p.InputLimits)
	return p, err
}

func (h *modelHubImpl) getProviderForModelLocked(target RouteTarget) (ProviderConfig, error) {
	idx := h.findProviderIndexLocked(target.ProviderID)
	if idx < 0 {
		return ProviderConfig{}, fmt.Errorf("供应商 %q 不存在", target.ProviderID)
	}
	p := h.providers[idx]
	if !p.Enabled || target.Model == "" || (target.Model != p.DefaultModel && !slices.Contains(p.Models, target.Model)) {
		return ProviderConfig{}, fmt.Errorf("供应商 %s 未启用模型 %q", p.Name, target.Model)
	}
	return p, nil
}

func (h *modelHubImpl) GetInputTokenLimit(target *RouteTarget) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.getInputTokenLimitLocked(target)
}

func (h *modelHubImpl) getInputTokenLimitLocked(target *RouteTarget) int {
	if target != nil {
		if idx := h.findProviderIndexLocked(target.ProviderID); idx >= 0 {
			return h.providers[idx].InputLimits[target.Model]
		}
		return 0
	}
	route, ok := h.turnClient.(*failoverModelClient)
	if !ok {
		return 0
	}
	limit := 0
	for _, candidate := range route.candidates {
		idx := h.findProviderIndexLocked(candidate.providerID)
		if idx < 0 {
			continue
		}
		n := h.providers[idx].InputLimits[candidate.model]
		if n > 0 && (limit == 0 || n < limit) {
			limit = n
		}
	}
	return limit
}

func (h *modelHubImpl) GetConversationModel(target *RouteTarget) (agent.ModelClient, int, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if target == nil {
		return h.turnClient, h.getInputTokenLimitLocked(nil), nil
	}
	p, err := h.getProviderForModelLocked(*target)
	if err != nil {
		return nil, 0, err
	}
	client, err := buildProtocolClient(p, target.Model)
	return client, p.InputLimits[target.Model], err
}

// GetClaudeEndpoint 返回此来源提供的 Anthropic Messages 地址和认证凭据。
func (p ProviderConfig) GetClaudeEndpoint() (string, string) {
	base := strings.TrimSuffix(strings.TrimRight(p.BaseURL, "/"), "/v1")
	switch {
	case p.Protocol == ProtocolAnthropic:
		return base, p.APIKey
	case p.PresetID == "kimi" && p.Protocol == ProtocolOpenAI && (base == "https://api.moonshot.cn" || base == "https://api.moonshot.ai"):
		return base + "/anthropic", p.APIKey
	case p.PresetID == "magpie" && p.Protocol == ProtocolOpenAI:
		if p.APIKey == "" && isLoopbackURL(base) {
			return base, "magpie-aura"
		}
		return base, p.APIKey
	default:
		return "", ""
	}
}

func buildProtocolClient(p ProviderConfig, modelID string) (agent.ModelClient, error) {
	switch p.Protocol {
	case ProtocolAnthropic:
		return agent.NewAnthropicModelClient(agent.NewAnthropicModelClientOpt(p.BaseURL, p.APIKey, modelID))
	case ProtocolGemini:
		return agent.NewGeminiModelClient(agent.NewGeminiModelClientOpt(p.BaseURL, p.APIKey, modelID))
	case ProtocolOpenAI:
		key := p.APIKey
		if p.PresetID == "magpie" && key == "" && isLoopbackURL(p.BaseURL) {
			key = "magpie-aura"
		}
		opt := agent.NewOpenAIModelClientOpt(p.BaseURL, key, modelID)
		if p.PresetID == "openrouter" {
			opt.ExtraHeaders = map[string]string{
				"HTTP-Referer": "https://github.com/hblovo/aura",
				"X-Title":      "Aura",
			}
		}
		return agent.NewOpenAIModelClient(opt)
	default:
		return nil, fmt.Errorf("unsupported protocol %q", p.Protocol)
	}
}

// getLocalMagpieURL 读取用户选定的端口，并通过网关公开的身份接口确认本机服务。
func getLocalMagpieURL(ctx context.Context, timeout time.Duration) (string, error) {
	configDir := os.Getenv("XDG_CONFIG_HOME")
	if configDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		configDir = filepath.Join(home, ".config")
	}
	settings := struct {
		Port int `json:"port"`
	}{Port: 3425}
	data, err := os.ReadFile(filepath.Join(configDir, "magpie", "settings.json"))
	if err == nil {
		if err := json.Unmarshal(data, &settings); err != nil {
			return "", fmt.Errorf("无法读取 Magpie 端口: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if settings.Port < 1 || settings.Port > 65535 {
		return "", fmt.Errorf("Magpie 端口无效: %d", settings.Port)
	}
	origin := fmt.Sprintf("http://127.0.0.1:%d", settings.Port)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/api/hello", nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("无法连接本机 Magpie，请确认网关已启动: %w", err)
	}
	defer resp.Body.Close()
	var hello struct {
		Name string `json:"name"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&hello) != nil || hello.Name != "magpie" {
		return "", fmt.Errorf("端口 %d 未返回 Magpie 网关标识", settings.Port)
	}
	return origin + "/v1", nil
}

func probeUpstreamModels(ctx context.Context, timeout time.Duration, protocol Protocol, baseURL, apiKey string) (DiscoverResult, error) {
	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	var endpoint string
	switch protocol {
	case ProtocolAnthropic:
		if strings.HasSuffix(baseURL, "/v1") {
			endpoint = baseURL + "/models"
		} else {
			endpoint = baseURL + "/v1/models"
		}
	case ProtocolGemini:
		endpoint = baseURL + "/models"
	default:
		endpoint = baseURL + "/models"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return DiscoverResult{}, err
	}
	switch protocol {
	case ProtocolAnthropic:
		req.Header.Set("anthropic-version", "2023-06-01")
		if apiKey != "" {
			req.Header.Set("x-api-key", apiKey)
		}
	case ProtocolGemini:
		if apiKey != "" {
			req.Header.Set("x-goog-api-key", apiKey)
		}
	default:
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return DiscoverResult{}, fmt.Errorf("无法连接 %s: %w", baseURL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return DiscoverResult{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		preview := strings.TrimSpace(string(body))
		if len(preview) > 180 {
			preview = preview[:180] + "..."
		}
		return DiscoverResult{}, fmt.Errorf("上游返回 HTTP %d: %s", resp.StatusCode, preview)
	}

	switch protocol {
	case ProtocolGemini:
		var parsed struct {
			Models []struct {
				Name       string `json:"name"`
				InputLimit int    `json:"inputTokenLimit"`
			} `json:"models"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return DiscoverResult{}, fmt.Errorf("解析 Gemini 模型目录失败: %w", err)
		}
		limits := map[string]int{}
		models := make([]string, 0, len(parsed.Models))
		for _, m := range parsed.Models {
			id := strings.TrimPrefix(strings.TrimSpace(m.Name), "models/")
			if id != "" {
				models = append(models, id)
				if m.InputLimit > 0 {
					limits[id] = m.InputLimit
				}
			}
		}
		sort.Strings(models)
		return DiscoverResult{Models: dedupeStrings(models), InputLimits: limits}, nil

	default:
		var parsed struct {
			Data []struct {
				ID         string `json:"id"`
				InputLimit int    `json:"max_input_tokens"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return DiscoverResult{}, fmt.Errorf("解析模型目录失败: %w", err)
		}
		limits := map[string]int{}
		models := make([]string, 0, len(parsed.Data))
		for _, m := range parsed.Data {
			id := strings.TrimSpace(m.ID)
			if id != "" {
				models = append(models, id)
				if m.InputLimit > 0 {
					limits[id] = m.InputLimit
				}
			}
		}
		sort.Strings(models)
		return DiscoverResult{Models: dedupeStrings(models), InputLimits: limits}, nil
	}
}

// ==================== 辅助函数 ====================

func validateEndpointURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("API 地址不能为空")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("API 地址格式无效")
	}
	local := isLoopbackHost(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return errors.New("远程模型地址必须使用 HTTPS（本机地址允许 HTTP）")
	}
	return nil
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return isLoopbackHost(u.Hostname())
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

func sanitizeProvider(p ProviderConfig) ProviderView {
	endpoint, _ := p.GetClaudeEndpoint()
	return ProviderView{
		InputLimits:   maps.Clone(p.InputLimits),
		ID:            p.ID,
		PresetID:      p.PresetID,
		Name:          p.Name,
		Protocol:      p.Protocol,
		BaseURL:       p.BaseURL,
		HasKey:        p.APIKey != "",
		KeyHint:       maskKey(p.APIKey),
		Models:        append([]string(nil), p.Models...),
		DefaultModel:  p.DefaultModel,
		Enabled:       p.Enabled,
		LastStatus:    p.LastStatus,
		LastLatencyMs: p.LastLatencyMs,
		UpdatedAt:     p.UpdatedAt,

		SupportsClaude: endpoint != "",
	}
}

func maskKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	if len(key) <= 8 {
		return "••••"
	}
	return key[:4] + "••••" + key[len(key)-4:]
}

func dedupeStrings(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, s := range items {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func containsString(items []string, target string) bool {
	for _, s := range items {
		if s == target {
			return true
		}
	}
	return false
}

func cloneRoutes(routes []RouteGroup) []RouteGroup {
	out := make([]RouteGroup, len(routes))
	for i, r := range routes {
		r.Targets = append([]RouteTarget(nil), r.Targets...)
		out[i] = r
	}
	return out
}
