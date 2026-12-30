package modelhub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const localMagpieID = "magpie-local"

// LocalMagpie 只管理本次 Aura 启动的进程，外部实例仅通过 HTTP 访问。
type LocalMagpie struct {
	paused          bool
	authorizing     atomic.Bool
	hub             ModelHub
	binary          string
	requests        chan magpieRequest
	done            chan struct{}
	process         *os.Process
	exited          chan error
	origin          string
	refreshInterval time.Duration
}

type LocalMagpieOpt struct {
	Hub             ModelHub
	Binary          string
	RefreshInterval time.Duration
}

func NewLocalMagpie(opt LocalMagpieOpt) *LocalMagpie {
	if opt.RefreshInterval <= 0 {
		opt.RefreshInterval = time.Minute
	}
	return &LocalMagpie{hub: opt.Hub, refreshInterval: opt.RefreshInterval, binary: opt.Binary, requests: make(chan magpieRequest), done: make(chan struct{})}
}

// Run 串行处理本机网关的启动、同步和退出。启动失败不影响其他供应商。
func (g *LocalMagpie) Run(ctx context.Context) {
	defer close(g.done)
	defer g.stop()
	if _, err := g.handle(ctx, magpieRestore); err != nil && ctx.Err() == nil {
		log.Printf("Magpie 自动连接失败，已保留原配置: %v", err)
	}
	ticker := time.NewTicker(g.refreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-g.exited:
			g.process, g.exited = nil, nil
		case <-ticker.C:
			// 定期同步只访问已连接且在线的网关，不重启用户已停止的进程。
			_, _ = g.handle(ctx, magpieRefresh)
		case req := <-g.requests:
			call, cancel := context.WithCancel(req.ctx)
			unlink := context.AfterFunc(ctx, cancel)
			status, err := g.handle(call, req.action)
			unlink()
			cancel()
			req.reply <- magpieResponse{status, err}
		}
	}
}

func (g *LocalMagpie) Request(ctx context.Context, action MagpieAction) (MagpieStatus, error) {
	reply := make(chan magpieResponse, 1)
	select {
	case <-ctx.Done():
		return MagpieStatus{}, ctx.Err()
	case <-g.done:
		return MagpieStatus{}, errors.New("网关管理已退出")
	case g.requests <- magpieRequest{ctx, action, reply}:
	}
	select {
	case <-ctx.Done():
		return MagpieStatus{}, ctx.Err()
	case res := <-reply:
		return res.status, res.err
	}
}

func (g *LocalMagpie) getProvider(origin string) *ProviderView {
	var matching *ProviderView
	for _, p := range g.hub.GetSnapshot().Providers {
		if p.PresetID != "magpie" || p.Protocol != ProtocolOpenAI || p.HasKey || !p.Enabled {
			continue
		}
		if p.ID == localMagpieID && strings.HasPrefix(p.BaseURL, "http://127.0.0.1:") {
			return &p
		}
		// 只复用同一端点的手动来源，不覆盖其他端口的网关。
		if p.BaseURL == origin+"/v1" {
			matching = &p
		}
	}
	return matching
}

func (g *LocalMagpie) handle(ctx context.Context, action MagpieAction) (MagpieStatus, error) {
	var s MagpieStatus
	// 用户手动停止后，重新打开模型列表不应再次启动进程。
	prepare := action == MagpiePrepare
	if prepare {
		if g.paused {
			action = MagpieInspect
		} else {
			action = MagpieConnect
		}
	} else if action == MagpieConnect {
		g.paused = false
	}
	if action == MagpieStop {
		if g.process == nil {
			return s, errors.New("不能停止外部 Magpie 实例")
		}
		g.stop()
		g.paused = true
	}
	s.Paused = g.paused
	if f, err := os.Stat(g.binary); err == nil && f.Mode().IsRegular() && f.Mode().Perm()&0111 != 0 {
		s.Bundled = true
	}
	origin, err := getMagpieOrigin()
	if err != nil {
		return s, err
	}
	if g.process != nil && origin != g.origin {
		if action == MagpieConnect {
			g.stop()
		} else {
			origin = g.origin
		}
	}
	s.Managed = g.process != nil
	prev := g.getProvider(origin)
	if prev != nil {
		s.ProviderID = prev.ID
		s.ModelCount = len(prev.Models)
		s.UpdatedAt = prev.UpdatedAt
	} else if action == magpieRestore || action == magpieRefresh {
		return s, nil
	}
	version, err := probeMagpie(ctx, origin, 1500*time.Millisecond)
	if err != nil {
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return s, err
		}
		if action != MagpieConnect && action != magpieRestore {
			return s, nil
		}
		if g.process != nil {
			return s, errors.New("内置网关未响应，请停止后重新连接")
		}
		if !s.Bundled {
			if prepare {
				return s, nil
			}
			return s, errors.New("请打开本机 Magpie，或使用包含网关的 Aura 发行包")
		}
		version, err = g.start(ctx, origin)
		if err != nil {
			return s, err
		}
		s.Managed = true
	}
	s.Online, s.Version = true, version
	if action == MagpieStop || action == MagpieInspect {
		return s, nil
	}
	catalog, err := g.hub.DiscoverModels(ctx, DiscoverRequest{PresetID: "magpie", BaseURL: origin + "/v1"})
	if err != nil {
		return s, errors.New("无法读取 Magpie 模型目录，请检查网关后重试")
	}
	if err = ctx.Err(); err != nil {
		return s, err
	}
	if len(catalog.Models) == 0 {
		s.Empty = true
		return s, nil
	}
	if prev != nil && prev.LastStatus == "ok" && prev.BaseURL == catalog.BaseURL && slices.Equal(prev.Models, catalog.Models) && maps.Equal(prev.InputLimits, catalog.InputLimits) {
		return s, nil
	}
	saved, err := g.hub.SyncLocalMagpie(prev, catalog)
	if err != nil {
		return s, err
	}
	s.ProviderID, s.UpdatedAt = saved.ID, saved.UpdatedAt
	s.ModelCount = len(catalog.Models)
	return s, nil
}

func magpieEnvironment() []string {
	env := []string{"MAGPIE_NO_STATS=1", "MAGPIE_NO_INSTALL=1"}
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "AURA_") && !strings.HasPrefix(v, "MAGPIE_") {
			env = append(env, v)
		}
	}
	return env
}

// AuthorizeSubscription 等待本机浏览器回调，授权链接、账户和凭据均不进入 Aura 的响应或日志。
func (g *LocalMagpie) AuthorizeSubscription(ctx context.Context, provider string, acceptRisk bool) error {
	switch provider {
	case "codex":
	case "claude":
		if !acceptRisk {
			return errors.New("请先确认 Claude 订阅使用风险")
		}
	default:
		return errors.New("不支持此订阅来源")
	}
	if !g.authorizing.CompareAndSwap(false, true) {
		return errors.New("已有订阅正在授权，请完成或取消后再试")
	}
	defer g.authorizing.Store(false)
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, g.binary, "accounts", "add", provider)
	cmd.Dir = filepath.Dir(g.binary)
	cmd.Env = magpieEnvironment()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if provider == "claude" {
		// 只转交用户已明确确认的风险提示，安装或其他交互需在本机终端进行。
		cmd.Stdin = strings.NewReader("yes\n")
	}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return errors.New("授权超时或已取消，请重试")
		}
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("请使用包含 Magpie 的 Aura 发行包")
		}
		return errors.New("授权未完成，请在本机终端运行 aura subscription login " + provider + " 查看提示")
	}
	return nil
}

func (g *LocalMagpie) start(ctx context.Context, origin string) (string, error) {
	cmd := exec.Command(g.binary, "serve")
	cmd.Dir = filepath.Dir(g.binary)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(magpieEnvironment(), "MAGPIE_ADDR="+strings.TrimPrefix(origin, "http://"))
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("启动内置 Magpie 失败: %w", err)
	}
	exited := make(chan error, 1)
	g.process, g.exited, g.origin = cmd.Process, exited, origin
	go func() { exited <- cmd.Wait() }()
	ready, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	tick := time.NewTicker(120 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ready.Done():
			g.stop()
			return "", fmt.Errorf("等待 Magpie 启动失败: %w", ready.Err())
		case <-exited:
			g.process, g.exited = nil, nil
			return "", errors.New("内置 Magpie 在启动时退出，请检查端口或配置")
		case <-tick.C:
			version, err := probeMagpie(ready, origin, time.Second)
			if err == nil {
				return version, nil
			}
			if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, context.DeadlineExceeded) {
				g.stop()
				return "", err
			}
		}
	}
}

func (g *LocalMagpie) stop() {
	if g.process == nil {
		return
	}
	_ = g.process.Signal(syscall.SIGTERM)
	select {
	case <-g.exited:
	case <-time.After(4 * time.Second):
		_ = syscall.Kill(-g.process.Pid, syscall.SIGKILL)
		<-g.exited
	}
	g.process, g.exited = nil, nil
}

func (h *modelHubImpl) SyncLocalMagpie(prev *ProviderView, catalog DiscoverResult) (ProviderView, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	cfg := ProviderConfig{ID: localMagpieID, PresetID: "magpie", Name: "Magpie"}
	if prev != nil {
		cfg.ID = prev.ID
	}
	idx := h.findProviderIndexLocked(cfg.ID)
	if prev != nil {
		if idx < 0 || !reflect.DeepEqual(sanitizeProvider(h.providers[idx]), *prev) {
			return ProviderView{}, errors.New("模型来源已变更，请重新同步")
		}
		cfg = h.providers[idx]
		for _, route := range h.routes {
			for _, target := range route.Targets {
				if target.ProviderID == cfg.ID && !slices.Contains(catalog.Models, target.Model) {
					return ProviderView{}, fmt.Errorf("路由组 %s 正在引用已移除的模型 %s，请调整后同步", route.Name, target.Model)
				}
			}
		}
		if h.active.Mode == ActiveModeProvider && h.active.ProviderID == cfg.ID {
			active := h.active.Model
			if active == "" {
				active = cfg.DefaultModel
			}
			if active != "" && !slices.Contains(catalog.Models, active) {
				return ProviderView{}, errors.New("当前模型已从 Magpie 移除，请先切换模型再同步")
			}
		}
	} else if idx >= 0 {
		return ProviderView{}, errors.New("本机网关来源 ID 已被占用，请检查现有来源")
	}
	cfg.BaseURL, cfg.Models, cfg.InputLimits = catalog.BaseURL, catalog.Models, catalog.InputLimits
	if !slices.Contains(cfg.Models, cfg.DefaultModel) {
		cfg.DefaultModel = ""
	}
	cfg.LastStatus, cfg.LastLatencyMs = "ok", catalog.LatencyMs
	return h.upsertProviderLocked(cfg)
}

func getMagpieOrigin() (string, error) {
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
	return fmt.Sprintf("http://127.0.0.1:%d", settings.Port), nil
}

func getLocalMagpieURL(ctx context.Context, timeout time.Duration) (string, error) {
	origin, err := getMagpieOrigin()
	if err != nil {
		return "", err
	}
	if _, err := probeMagpie(ctx, origin, timeout); err != nil {
		return "", err
	}
	return origin + "/v1", nil
}

func probeMagpie(ctx context.Context, origin string, timeout time.Duration) (string, error) {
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
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&hello) != nil || hello.Name != "magpie" {
		return "", fmt.Errorf("%s 未返回 Magpie 网关标识", origin)
	}
	return hello.Version, nil
}
