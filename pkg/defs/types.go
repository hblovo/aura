// Package defs 定义 Aura 跨模块共享的核心领域标识与统一 Item 时间线模型。
package defs

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// ==================== 领域标识 ====================

// ConversationID 标识一次对话任务。
type ConversationID string

// SessionID 标识对话内一个 Agent 的工作线。
type SessionID string

// TurnID 标识 Session 内由一次输入触发的执行轮次。
type TurnID string

// ItemID 标识时间线中的单条持久化记录。
type ItemID string

// NewID 生成带前缀的随机唯一标识。
func NewID(prefix string) string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(raw[:]))
}

// ==================== 统一 Item 模型 ====================

// ItemKind 区分时间线中不同种类的业务事实。
type ItemKind string

const (
	ItemKindContextSummary ItemKind = "context_summary"
	ItemKindMessage        ItemKind = "message"
	ItemKindToolCall       ItemKind = "tool_call"
	ItemKindToolResult     ItemKind = "tool_result"
	ItemKindError          ItemKind = "error"
)

// ApprovalRequest 描述一次需要操作者确认的高危工具调用。
type ApprovalRequest struct {
	ID       string `json:"id"`
	CallID   string `json:"call_id"`
	ToolName string `json:"tool_name"`
	Summary  string `json:"summary"`
	Reason   string `json:"reason"`
}

// Role 标识消息发送方角色。
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// ContextSummary 记录摘要覆盖的最后一条原文以及模型生成的摘要。
type ContextSummary struct {
	Through ItemID `json:"through_item_id"`
	Text    string `json:"text"`
}

// Item 是 Session 时间线中的统一记录单元，UI 渲染、上下文组装和持久化共用同一结构。
type Item struct {
	ContextSummary *ContextSummary `json:"context_summary,omitempty"`
	ID             ItemID          `json:"id"`
	TurnID         TurnID          `json:"turn_id,omitempty"`
	Kind           ItemKind        `json:"kind"`
	CreatedAt      int64           `json:"created_at"`
	Message        *Message        `json:"message,omitempty"`
	ToolCall       *ToolCall       `json:"tool_call,omitempty"`
	ToolResult     *ToolResult     `json:"tool_result,omitempty"`
	Error          *ErrorItem      `json:"error,omitempty"`
}

// TurnStatus 表示一次持久化轮次的生命周期状态。
type TurnStatus string

const (
	TurnStatusRunning     TurnStatus = "running"
	TurnStatusCompleted   TurnStatus = "completed"
	TurnStatusInterrupted TurnStatus = "interrupted"
	TurnStatusFailed      TurnStatus = "failed"
)

// DeltaKind 区分流式增量片段属于正文文本还是推理思考过程。
type DeltaKind string

const (
	DeltaKindText      DeltaKind = "text"
	DeltaKindReasoning DeltaKind = "reasoning"
)

// TurnRecord 记录轮次的启动、首字与终态，供重启恢复与运行记录展示。
type TurnRecord struct {
	// ThreadSynced 表示本会话的原生线程已收到截至该轮的有效上下文，分支不继承。
	ThreadSynced    bool       `json:"thread_synced,omitempty"`
	HarnessID       string     `json:"harness_id,omitempty"`
	Model           string     `json:"model,omitempty"`
	ProviderID      string     `json:"provider_id,omitempty"`
	ProviderName    string     `json:"provider_name,omitempty"`
	Compaction      bool       `json:"compaction,omitempty"`
	TurnID          TurnID     `json:"turn_id"`
	InputID         string     `json:"input_id,omitempty"`
	ClientRequestID string     `json:"client_request_id,omitempty"`
	Status          TurnStatus `json:"status"`
	Error           string     `json:"error,omitempty"`
	StartedAt       int64      `json:"started_at,omitempty"`
	FirstTokenAt    int64      `json:"first_token_at,omitempty"`
	UpdatedAt       int64      `json:"updated_at"`
}

// Attachment 是消息引用的文件快照。正文日志只保存元信息。
type Attachment struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Size      int    `json:"size"`
	SHA256    string `json:"sha256"`
}

func (a Attachment) Path(conv ConversationID) string {
	return filepath.Join(".aura", "conversations", string(conv), "attachments", a.ID, a.Name)
}
func (a Attachment) IsImage() bool {
	switch a.MediaType {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return true
	}
	return false
}

// GetModelText 组合用户输入、提交时的扩展上下文和附件路径。
func (m Message) GetModelText(conv ConversationID) string {
	var b strings.Builder
	if m.InputContext != "" {
		b.WriteString(m.InputContext)
		b.WriteString("\n\n")
	}
	b.WriteString(m.Text)
	for _, a := range m.Attachments {
		fmt.Fprintf(&b, "\n[会话附件] %q", a.Path(conv))
	}
	return b.String()
}

// InputImage 携带本轮请求的视觉输入，不进入会话日志。
type InputImage struct {
	MediaType string
	Data      string
}

func (i InputImage) DataURL() string { return "data:" + i.MediaType + ";base64," + i.Data }

// Message 表示用户或助手的文本消息，助手消息可附带思考过程。
type Message struct {
	InputContext string       `json:"input_context,omitempty"`
	Attachments  []Attachment `json:"attachments,omitempty"`
	Role         Role         `json:"role"`
	Text         string       `json:"text"`
	Reasoning    string       `json:"reasoning,omitempty"`
}

// ToolCall 表示模型发起的一次工具调用。
type ToolCall struct {
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	CallID           string          `json:"call_id"`
	Name             string          `json:"name"`
	Arguments        json.RawMessage `json:"arguments"`
}

// ToolResult 表示与 CallID 对应的工具执行输出。
type ToolResult struct {
	CallID  string `json:"call_id"`
	Name    string `json:"name"`
	Output  string `json:"output"`
	IsError bool   `json:"is_error,omitempty"`
}

// ErrorItem 记录一次模型或执行期错误。
type ErrorItem struct {
	Message string `json:"message"`
}
