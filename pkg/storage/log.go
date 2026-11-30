// Package storage 定义日志优先的持久化接口。
package storage

import (
	"context"
	"encoding/json"
)

// StreamPath 是日志流所在的一级目录（例如对话 ID），只允许字母、数字、`_` 和 `-`。
type StreamPath string

// StreamID 标识同一 Path 下的一条日志流（例如 Session ID）。
type StreamID string

// Ordinal 是日志流内从 1 开始严格递增的序号；0 仅用作初始游标。
type Ordinal uint64

// LogEntry 是日志流中已持久化的一条 JSON 记录。
type LogEntry struct {
	Ordinal   Ordinal         `json:"ordinal"`
	UpdatedAt int64           `json:"updated_at"`
	Payload   json.RawMessage `json:"payload"`
}

// LogEntryInfo 记录刚追加的日志序号与时间戳。
type LogEntryInfo struct {
	Ordinal   Ordinal
	UpdatedAt int64
}

// ListLogEntriesRequest 指定一次分页读取日志的条件。
type ListLogEntriesRequest struct {
	Path     StreamPath
	StreamID StreamID
	// Cursor 为 0 时从头读取；非 0 时读取序号大于 Cursor 的条目。
	Cursor Ordinal
	// Limit 小于等于 0 时返回全部剩余条目。
	Limit int
}

// Page 是游标分页结果；Next 为 0 表示没有下一页。
type Page[T any, C any] struct {
	Items []T
	Next  C
}

// LogStorage 保存按流追加的 JSON 记录，作为对话历史的唯一事实来源。
type LogStorage interface {
	// Append 将一批 JSON Payload 顺序追加并刷盘，返回分配的序号和时间戳。
	Append(ctx context.Context, path StreamPath, streamID StreamID, payloads ...json.RawMessage) ([]LogEntryInfo, error)
	// List 按序号升序分页读取日志流；流不存在时返回空页。
	List(ctx context.Context, request ListLogEntriesRequest) (Page[LogEntry, Ordinal], error)
	// ListPaths 返回所有已存在的日志目录，按名称升序排列。
	ListPaths(ctx context.Context) ([]StreamPath, error)
	// DeletePath 删除指定 Path 下的全部日志流；不存在时不报错。
	DeletePath(ctx context.Context, path StreamPath) error
}
