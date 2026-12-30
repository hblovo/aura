// Package harness 定义外部执行引擎（如 Codex app-server、ACP 驱动）的会话契约与本机探测模型。
package harness

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/modelhub"
)

// ErrSteerUnsupported 表示当前外部引擎不支持在运行轮次中途直接注入补充，调用方应将其转入下一轮队列。
var ErrSteerUnsupported = errors.New("mid-turn steer is not supported by this harness")

// ==================== 引擎标识与能力描述 ====================

// ID 标识一种执行引擎。
type ID string

const (
	IDBuiltin     ID = "builtin"
	IDCodex       ID = "codex"
	IDClaudeCode  ID = "claude-code"
	IDAntigravity ID = "antigravity"
)

// Descriptor 描述本机探测到的一种执行引擎状态与实际支持的能力边界。
type Descriptor struct {
	ID               ID     `json:"id"`
	Name             string `json:"name"`
	Protocol         string `json:"protocol"`
	Command          string `json:"command,omitempty"`
	Available        bool   `json:"available"`
	Version          string `json:"version,omitempty"`
	StatusReason     string `json:"status_reason,omitempty"`
	SupportsSteer    bool   `json:"supports_steer"`
	SupportsApproval bool   `json:"supports_approval"`
	SupportsResume   bool   `json:"supports_resume"`
}

// ==================== 外部会话生命周期契约 ====================

// TurnCallbacks 由宿主 Session 提供，接收外部引擎在单轮执行中产生的增量、完整条目与审批请求。
type TurnCallbacks struct {
	// Instructions 是本轮的宿主规则，Handoff 是目标线程尚未接收的历史资料，两者都不能进入用户正文。
	Instructions string
	Handoff      string
	// OnModel 在原生引擎确认会话模型后报告模型标识。
	OnModel func(string)
	// OnHandoff 仅在外部线程确认接收历史后触发，模型回复失败时仍须保留交接边界。
	OnHandoff func()
	Images    []defs.InputImage
	// ReasoningEffort 可选，用于按轮次覆盖外部引擎的推理强度。
	ReasoningEffort defs.ReasoningEffort
	// OnDelta 推送尚未结束的助手文本增量。
	OnDelta func(itemID defs.ItemID, delta string)
	// OnReasoningDelta 推送尚未结束的助手思考过程增量。
	OnReasoningDelta func(itemID defs.ItemID, delta string)
	// OnItem 提交一条完整产出（消息、工具调用、工具结果或错误），由宿主负责持久化与广播。
	OnItem func(ctx context.Context, item *defs.Item) error
	// Approve 将外部引擎发起的操作审批转发给操作者，返回 true 表示放行。
	Approve func(ctx context.Context, req defs.ApprovalRequest) (bool, error)
}

// ExternalSession 持有一个外部 Harness 子进程及原生线程绑定，跨多轮对话复用。
type ExternalSession interface {
	// GetHarnessID 返回所属引擎标识。
	GetHarnessID() ID
	// GetNativeThreadID 返回外部引擎分配的原生会话/线程 ID，用于跨重启恢复。
	GetNativeThreadID() string
	// RunTurn 在外部引擎上启动并等待一轮执行完成；ctx 取消时向外部引擎请求中断。
	RunTurn(ctx context.Context, prompt string, callbacks TurnCallbacks) error
	// Steer 尝试向正在运行的外部轮次追加补充输入；不支持或无活动轮次时返回错误。
	Steer(ctx context.Context, text string) error
	// Close 终止底层子进程组并等待资源完全释放。
	Close() error
}

// Factory 根据工作目录与可选的已保存原生线程 ID 构造外部引擎会话。
type Factory func(workspaceDir string, resumeThreadID string) (ExternalSession, error)

// ==================== 外部引擎 JSON-RPC 消息 ====================

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ModelCatalog 是当前工作区提供给 Web 和 Codex 客户端的可选组合。
type ModelCatalog struct {
	Workspace string        `json:"workspace"`
	Choices   []ModelChoice `json:"choices"`
}

// ModelChoice 用引擎和完整目标定位选项；无目标时沿用引擎默认设置。
type ModelChoice struct {
	Engine     ID                    `json:"harness_id"`
	EngineName string                `json:"engine_name"`
	Target     *modelhub.RouteTarget `json:"model_target"`
	Source     string                `json:"source"`
	Logo       string                `json:"logo"`
	Protocol   string                `json:"protocol"`
}
