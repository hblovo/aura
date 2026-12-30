package server

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"

	"github.com/hblovo/aura/pkg/modelhub"
)

type modelHubResponse struct {
	modelhub.HubSnapshot
	CanManageSecrets bool `json:"can_manage_secrets"`
	CanManageLocal   bool `json:"can_manage_local"`
}

func isLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

func (s *serverImpl) requireLoopback(w http.ResponseWriter, r *http.Request) bool {
	if isLoopbackRequest(r) {
		return true
	}
	writeJSON(w, http.StatusForbidden, map[string]string{
		"error": "请在运行 Aura 的本机上管理 API 密钥与供应商地址",
	})
	return false
}

func (s *serverImpl) handleGetModelHub(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, modelHubResponse{
		HubSnapshot:      s.opt.ModelHub.GetSnapshot(),
		CanManageSecrets: isLoopbackRequest(r),
		CanManageLocal:   isDirectLocalRequest(r),
	})
}

func (s *serverImpl) handleUpsertProvider(w http.ResponseWriter, r *http.Request) {
	if !s.requireLoopback(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var cfg modelhub.ProviderConfig
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "供应商配置格式无效"})
		return
	}
	if id := r.PathValue("id"); id != "" {
		cfg.ID = id
	}
	view, err := s.opt.ModelHub.UpsertProvider(cfg)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"provider": view,
		"hub": modelHubResponse{
			HubSnapshot:      s.opt.ModelHub.GetSnapshot(),
			CanManageSecrets: true,
			CanManageLocal:   isDirectLocalRequest(r),
		},
	})
}

func (s *serverImpl) handleDeleteProvider(w http.ResponseWriter, r *http.Request) {
	if !s.requireLoopback(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	id := r.PathValue("id")
	if err := s.opt.ModelHub.DeleteProvider(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, modelHubResponse{
		HubSnapshot:      s.opt.ModelHub.GetSnapshot(),
		CanManageSecrets: true,
		CanManageLocal:   isDirectLocalRequest(r),
	})
}

func (s *serverImpl) handleUpsertRoute(w http.ResponseWriter, r *http.Request) {
	if !s.requireLoopback(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var group modelhub.RouteGroup
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&group); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "路由配置格式无效"})
		return
	}
	if id := r.PathValue("id"); id != "" {
		group.ID = id
	}
	saved, err := s.opt.ModelHub.UpsertRoute(group)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"route": saved,
		"hub": modelHubResponse{
			HubSnapshot:      s.opt.ModelHub.GetSnapshot(),
			CanManageSecrets: true,
			CanManageLocal:   isDirectLocalRequest(r),
		},
	})
}

func (s *serverImpl) handleDeleteRoute(w http.ResponseWriter, r *http.Request) {
	if !s.requireLoopback(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	id := r.PathValue("id")
	if err := s.opt.ModelHub.DeleteRoute(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, modelHubResponse{
		HubSnapshot:      s.opt.ModelHub.GetSnapshot(),
		CanManageSecrets: true,
		CanManageLocal:   isDirectLocalRequest(r),
	})
}

func (s *serverImpl) handleSetActiveModel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var sel modelhub.ActiveSelection
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8*1024)).Decode(&sel); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "切换参数格式无效"})
		return
	}
	snap, err := s.opt.ModelHub.SetActive(sel)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, modelHubResponse{
		HubSnapshot:      snap,
		CanManageSecrets: isLoopbackRequest(r),
		CanManageLocal:   isDirectLocalRequest(r),
	})
}

func (s *serverImpl) handleDiscoverModels(w http.ResponseWriter, r *http.Request) {
	if !s.requireLoopback(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var req modelhub.DiscoverRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "探测参数格式无效"})
		return
	}
	res, err := s.opt.ModelHub.DiscoverModels(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *serverImpl) handleTestProvider(w http.ResponseWriter, r *http.Request) {
	if !s.requireLoopback(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var req modelhub.DiscoverRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "测试参数格式无效"})
		return
	}
	res, err := s.opt.ModelHub.TestProvider(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *serverImpl) handleMagpie(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !isDirectLocalRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "请从本机直接管理 Magpie"})
		return
	}
	action := modelhub.MagpieInspect
	switch r.Method {
	case http.MethodPost:
		action = modelhub.MagpieConnect
		if r.URL.Query().Get("auto") == "1" {
			action = modelhub.MagpiePrepare
		}
	case http.MethodDelete:
		action = modelhub.MagpieStop
	}
	status, err := s.opt.Magpie.Request(r.Context(), action)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *serverImpl) handleDevelopmentModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !isDirectLocalRequest(r) {
		writeJSON(w, 403, map[string]string{"error": "请从本机直接配置开发与评审模型"})
		return
	}
	var input struct {
		Codex  *modelhub.RouteTarget `json:"codex"`
		Claude *modelhub.RouteTarget `json:"claude"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(struct{})) != io.EOF || input.Codex == nil || input.Claude == nil {
		writeJSON(w, 400, map[string]string{"error": "请同时指定开发与评审配置"})
		return
	}
	models := modelhub.DevelopmentModels{Codex: *input.Codex, Claude: *input.Claude}
	if err := s.opt.ModelHub.SetDevelopmentModels(models); err != nil {
		writeJSON(w, 422, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, models)
}

func (s *serverImpl) handleSubscriptionLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !isDirectLocalRequest(r) {
		writeJSON(w, 403, map[string]string{"error": "请从本机直接授权订阅"})
		return
	}
	var input struct {
		AcceptRisk bool `json:"accept_risk"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(struct{})) != io.EOF {
		writeJSON(w, 400, map[string]string{"error": "无效的订阅授权请求"})
		return
	}
	if err := s.opt.Magpie.AuthorizeSubscription(r.Context(), r.PathValue("provider"), input.AcceptRisk); err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]bool{"authorized": true})
}
