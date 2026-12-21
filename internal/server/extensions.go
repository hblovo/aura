package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/extension"
	"github.com/hblovo/aura/pkg/session"
	"github.com/hblovo/aura/pkg/workspace"
)

// 客户端目录只包含展示字段。命令、参数、服务地址和认证信息保留在运行时。
type extensionCatalog struct {
	Version string                      `json:"version"`
	Error   string                      `json:"error,omitempty"`
	Plugins []extension.InstalledPlugin `json:"plugins"`
	Skills  []skillInfo                 `json:"skills"`
	Hooks   []hookInfo                  `json:"hooks"`
	Servers []serverInfo                `json:"servers"`
}

type skillInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"`
}

type hookInfo struct {
	Event     string `json:"event"`
	Matcher   string `json:"matcher"`
	Source    string `json:"source"`
	Timeout   int    `json:"timeout"`
	OnFailure string `json:"on_failure"`
}

type serverInfo struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Required   bool   `json:"required"`
	Disabled   bool   `json:"disabled"`
	Plugin     string `json:"plugin"`
	ConfigHash string `json:"config_hash"`
}

func (s *serverImpl) getExtensionPaths(w http.ResponseWriter) (string, string, bool) {
	w.Header().Set("Cache-Control", "no-store")
	if s.opt.Workspace == nil {
		http.Error(w, "工作区不可用", http.StatusServiceUnavailable)
		return "", "", false
	}
	dir, err := extension.GetDirectory()
	if err != nil {
		http.Error(w, "扩展配置目录不可用", http.StatusInternalServerError)
		return "", "", false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		http.Error(w, "用户目录不可用", http.StatusInternalServerError)
		return "", "", false
	}
	return dir, home, true
}

func (s *serverImpl) handleExtensionContext(w http.ResponseWriter, r *http.Request) {
	dir, home, ok := s.getExtensionPaths(w)
	if !ok {
		return
	}
	root := s.opt.Workspace.GetRootDirectory()
	rules, err := workspace.GetAgentsInstructions(r.Context(), s.opt.Workspace, home)
	if err != nil {
		http.Error(w, "无法读取 AGENTS.md", http.StatusInternalServerError)
		return
	}
	memory := workspace.NewMemoryFiles(dir, root)
	result := map[string]string{"rules": rules}
	for _, scope := range []string{"user", "project"} {
		body, truncated, err := memory.Read(scope+"/MEMORY.md", workspace.MemoryIndexLimit)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			result[scope] = "读取记忆索引失败"
			continue
		}
		if truncated {
			body = strings.ToValidUTF8(body, "") + "\n…（仅载入前 8 KiB）"
		}
		result[scope] = body
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *serverImpl) handleExtensions(w http.ResponseWriter, r *http.Request) {
	dir, home, ok := s.getExtensionPaths(w)
	if !ok {
		return
	}
	root := s.opt.Workspace.GetRootDirectory()
	snap, err := extension.LoadCatalogSnapshot(dir, root, home)
	if err != nil {
		http.Error(w, "无法读取扩展目录", http.StatusInternalServerError)
		return
	}
	if snap.Err != nil || snap.Catalog == nil {
		if r.PathValue("name") != "" {
			http.Error(w, "加载失败，请检查技能、Hook 和 MCP 配置与插件清单", http.StatusUnprocessableEntity)
			return
		}
		// 安装清单与有效扩展目录在同一读锁内捕获：即使配置或插件清单损坏，仍返回一致的版本号和脱敏插件清单以支持停用自救。
		writeJSON(w, http.StatusUnprocessableEntity, extensionCatalog{
			Version: snap.Version,
			Error:   "加载失败，请检查技能、Hook 和 MCP 配置与插件清单",
			Plugins: snap.Plugins,
			Skills:  []skillInfo{},
			Hooks:   []hookInfo{},
			Servers: []serverInfo{},
		})
		return
	}
	catalog := snap.Catalog
	if name := r.PathValue("name"); name != "" {
		skill, ok := catalog.Skills[name]
		if !ok {
			http.Error(w, "技能已不可用，请刷新列表", http.StatusNotFound)
			return
		}
		body, err := skill.GetContent()
		if err != nil {
			http.Error(w, "无法读取技能内容", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"content": body})
		return
	}
	info := extensionCatalog{
		Version: snap.Version,
		Plugins: snap.Plugins,
		Skills:  []skillInfo{},
		Hooks:   []hookInfo{},
		Servers: []serverInfo{},
	}
	for _, name := range slices.Sorted(maps.Keys(catalog.Skills)) {
		skill := catalog.Skills[name]
		source := "用户"
		if plugin, _, ok := strings.Cut(name, ":"); ok {
			source = plugin
		} else if skill.Project {
			source = "项目"
		}
		info.Skills = append(info.Skills, skillInfo{Name: name, Description: skill.Description, Source: source})
	}
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop"} {
		for _, hook := range catalog.Hooks[event] {
			info.Hooks = append(info.Hooks, hookInfo{Event: event, Matcher: hook.Pattern, Source: hook.Source, Timeout: cmp.Or(hook.Timeout, 60), OnFailure: cmp.Or(hook.OnFailure, "allow")})
		}
	}
	for _, server := range catalog.Servers {
		info.Servers = append(info.Servers, serverInfo{
			ID:         server.ID,
			Type:       server.Type,
			Required:   server.Required,
			Disabled:   server.Disabled,
			Plugin:     server.Plugin,
			ConfigHash: server.ConfigHash(),
		})
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *serverImpl) writePluginMutationError(w http.ResponseWriter, err error, fallback string) {
	switch {
	case errors.Is(err, extension.ErrPluginNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "插件未安装或标识无效"})
	case errors.Is(err, extension.ErrPluginSourceMissing):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "插件缺少来源记录，无法自动更新"})
	case errors.Is(err, extension.ErrVersionConflict):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "扩展目录已在其他位置变更，已需要刷新后重试"})
	case errors.Is(err, extension.ErrInvalidCatalog):
		reason := strings.TrimPrefix(err.Error(), extension.ErrInvalidCatalog.Error()+": ")
		if reason == "" || reason == err.Error() {
			reason = "扩展配置无法通过校验，已保留原配置"
		}
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": reason})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fallback})
	}
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func (s *serverImpl) handleSetPluginEnabled(w http.ResponseWriter, r *http.Request) {
	dir, _, ok := s.getExtensionPaths(w)
	if !ok {
		return
	}
	var body struct {
		Enabled *bool  `json:"enabled"`
		Version string `json:"version"`
	}
	if err := decodeStrictJSON(w, r, 4096, &body); err != nil || body.Enabled == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少有效的插件启停参数"})
		return
	}
	if strings.TrimSpace(body.Version) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少扩展目录版本，请刷新后重试"})
		return
	}
	res, err := extension.SetPluginEnabled(dir, r.PathValue("id"), *body.Enabled, body.Version)
	if err != nil {
		s.writePluginMutationError(w, err, "保存插件启停配置失败，已保留原配置")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *serverImpl) handleUpdatePlugin(w http.ResponseWriter, r *http.Request) {
	dir, _, ok := s.getExtensionPaths(w)
	if !ok {
		return
	}
	var body struct {
		Version string `json:"version"`
	}
	if err := decodeStrictJSON(w, r, 4096, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "无效的请求体"})
		return
	}
	if strings.TrimSpace(body.Version) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少扩展目录版本，请刷新后重试"})
		return
	}
	res, err := extension.UpdatePlugin(r.Context(), dir, r.PathValue("id"), body.Version)
	if err != nil {
		s.writePluginMutationError(w, err, "更新插件失败，已回滚到原版本")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *serverImpl) handleUninstallPlugin(w http.ResponseWriter, r *http.Request) {
	dir, _, ok := s.getExtensionPaths(w)
	if !ok {
		return
	}
	version := strings.TrimSpace(r.URL.Query().Get("version"))
	if version == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少扩展目录版本，请刷新后重试"})
		return
	}
	nextVersion, err := extension.UninstallPlugin(dir, r.PathValue("id"), version)
	if err != nil {
		s.writePluginMutationError(w, err, "卸载插件失败，已保留原配置")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": r.PathValue("id"), "version": nextVersion})
}

func (s *serverImpl) handleDiscoverMCP(w http.ResponseWriter, r *http.Request) {
	dir, home, ok := s.getExtensionPaths(w)
	if !ok {
		return
	}
	convID := defs.ConversationID(r.PathValue("id"))
	serverID := r.PathValue("server")
	if _, err := s.opt.Runtime.GetConversation(r.Context(), convID); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "会话不存在"})
		return
	}

	root := s.opt.Workspace.GetRootDirectory()
	catalog, err := extension.LoadCatalog(dir, root, home)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "扩展配置无效，请先修复配置或停用异常插件"})
		return
	}
	var target *extension.MCPServer
	for i := range catalog.Servers {
		if catalog.Servers[i].ID == serverID {
			target = &catalog.Servers[i]
			break
		}
	}
	if target == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "未找到指定的 MCP 服务"})
		return
	}
	if target.Disabled {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "该 MCP 服务已停用"})
		return
	}

	status, err := s.opt.Runtime.DiscoverMCPServer(r.Context(), convID, *target)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		switch {
		case errors.Is(err, session.ErrMCPDiscoveryBusy), errors.Is(err, session.ErrMCPDiscoveryConflict):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case strings.Contains(err.Error(), "conversation not found"):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "会话不存在"})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "执行 MCP 工具检查失败"})
		}
		return
	}
	writeJSON(w, http.StatusOK, status)
}
