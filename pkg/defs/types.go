// Package defs 定义 Aura 跨模块共享的核心领域标识与统一 Item 时间线模型。
package defs

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	ItemKindMessage    ItemKind = "message"
	ItemKindToolCall   ItemKind = "tool_call"
	ItemKindToolResult ItemKind = "tool_result"
	ItemKindError      ItemKind = "error"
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

// Item 是 Session 时间线中的统一记录单元，UI 渲染、上下文组装和持久化共用同一结构。
type Item struct {
	ID         ItemID      `json:"id"`
	Kind       ItemKind    `json:"kind"`
	CreatedAt  int64       `json:"created_at"`
	Message    *Message    `json:"message,omitempty"`
	ToolCall   *ToolCall   `json:"tool_call,omitempty"`
	ToolResult *ToolResult `json:"tool_result,omitempty"`
	Error      *ErrorItem  `json:"error,omitempty"`
}

// Message 表示用户或助手的文本消息。
type Message struct {
	Role Role   `json:"role"`
	Text string `json:"text"`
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
