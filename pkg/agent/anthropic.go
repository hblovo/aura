package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/hblovo/aura/pkg/defs"
)

const (
	defaultAnthropicBaseURL   = "https://api.anthropic.com"
	defaultAnthropicVersion   = "2023-06-01"
	defaultAnthropicMaxTokens = 8192
)

// anthropicModelClientImpl 通过原生 Anthropic Messages API 调用 Claude 系列模型。
type anthropicModelClientImpl struct {
	opt        AnthropicModelClientOpt
	httpClient *http.Client
}

// AnthropicModelClientOpt 是 Anthropic 原生客户端的只读配置。
type AnthropicModelClientOpt struct {
	BaseURL   string
	APIKey    string
	Model     string
	MaxTokens int
	Timeout   time.Duration
}

// NewAnthropicModelClientOpt 构造 Anthropic 原生客户端配置。
func NewAnthropicModelClientOpt(baseURL, apiKey, model string) AnthropicModelClientOpt {
	return AnthropicModelClientOpt{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		APIKey:    apiKey,
		Model:     model,
		MaxTokens: defaultAnthropicMaxTokens,
		Timeout:   120 * time.Second,
	}
}

// NewAnthropicModelClient 创建 Anthropic 原生 Messages API 客户端。
func NewAnthropicModelClient(opt AnthropicModelClientOpt) (ModelClient, error) {
	if strings.TrimSpace(opt.BaseURL) == "" {
		opt.BaseURL = defaultAnthropicBaseURL
	}
	opt.BaseURL = strings.TrimRight(strings.TrimSpace(opt.BaseURL), "/")
	if strings.TrimSpace(opt.Model) == "" {
		return nil, errors.New("model is required")
	}
	if opt.MaxTokens <= 0 {
		opt.MaxTokens = defaultAnthropicMaxTokens
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 120 * time.Second
	}
	return &anthropicModelClientImpl{
		opt:        opt,
		httpClient: &http.Client{Timeout: opt.Timeout},
	}, nil
}

type anthropicRequest struct {
	OutputConfig map[string]string  `json:"output_config,omitempty"`
	Model        string             `json:"model"`
	MaxTokens    int                `json:"max_tokens"`
	System       string             `json:"system,omitempty"`
	Messages     []anthropicMessage `json:"messages"`
	Tools        []anthropicTool    `json:"tools,omitempty"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicContentBlock struct {
	Source    map[string]string `json:"source,omitempty"`
	Type      string            `json:"type"`
	Text      string            `json:"text,omitempty"`
	ID        string            `json:"id,omitempty"`
	Name      string            `json:"name,omitempty"`
	Input     json.RawMessage   `json:"input,omitempty"`
	ToolUseID string            `json:"tool_use_id,omitempty"`
	Content   string            `json:"content,omitempty"`
	IsError   bool              `json:"is_error,omitempty"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anthropicResponse struct {
	Content []anthropicContentBlock `json:"content"`
	Error   *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (c *anthropicModelClientImpl) Complete(ctx context.Context, request ModelRequest) (ModelResponse, error) {
	tools := make([]anthropicTool, 0, len(request.Tools))
	for _, t := range request.Tools {
		schema := t.Parameters
		if len(bytes.TrimSpace(schema)) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		tools = append(tools, anthropicTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: schema,
		})
	}

	payload := anthropicRequest{
		Model:     c.opt.Model,
		MaxTokens: c.opt.MaxTokens,
		System:    strings.TrimSpace(request.SystemPrompt),
		Messages:  buildAnthropicMessages(request),
		Tools:     tools,
	}
	if effort := defs.GetModelEffort("anthropic", c.opt.Model, request.ReasoningEffort); effort != "" {
		payload.OutputConfig = map[string]string{"effort": effort}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return ModelResponse{}, err
	}

	endpoint := c.opt.BaseURL + "/v1/messages"
	if strings.HasSuffix(c.opt.BaseURL, "/v1") {
		endpoint = c.opt.BaseURL + "/messages"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return ModelResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", defaultAnthropicVersion)
	if strings.TrimSpace(c.opt.APIKey) != "" {
		req.Header.Set("x-api-key", c.opt.APIKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ModelResponse{}, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return ModelResponse{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ModelResponse{}, fmt.Errorf("anthropic api status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed anthropicResponse
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return ModelResponse{}, err
	}
	if parsed.Error != nil {
		return ModelResponse{}, errors.New(parsed.Error.Message)
	}

	var out ModelResponse
	var textParts []string
	for _, block := range parsed.Content {
		switch block.Type {
		case "text":
			if block.Text != "" {
				textParts = append(textParts, block.Text)
			}
		case "tool_use":
			args := block.Input
			if len(bytes.TrimSpace(args)) == 0 {
				args = json.RawMessage(`{}`)
			}
			callID := block.ID
			if callID == "" {
				callID = defs.NewID("call")
			}
			out.ToolCalls = append(out.ToolCalls, &defs.ToolCall{
				CallID:    callID,
				Name:      block.Name,
				Arguments: args,
			})
		}
	}
	out.Text = strings.Join(textParts, "\n")
	return out, nil
}

func buildAnthropicMessages(req ModelRequest) []anthropicMessage {
	var messages []anthropicMessage
	appendBlock := func(role string, block anthropicContentBlock) {
		if len(messages) > 0 && messages[len(messages)-1].Role == role {
			messages[len(messages)-1].Content = append(messages[len(messages)-1].Content, block)
			return
		}
		messages = append(messages, anthropicMessage{
			Role:    role,
			Content: []anthropicContentBlock{block},
		})
	}

	for _, item := range req.History {
		switch item.Kind {
		case defs.ItemKindMessage:
			if item.Message == nil {
				continue
			}
			if item.Message.Role == defs.RoleAssistant && strings.TrimSpace(item.Message.Text) == "" && len(item.Message.Attachments) == 0 {
				continue
			}
			role := "user"
			if item.Message.Role == defs.RoleAssistant {
				role = "assistant"
			}
			appendBlock(role, anthropicContentBlock{Type: "text", Text: item.Message.GetModelText(req.ConversationID)})
			if item.ID == req.ImageItemID {
				for _, img := range req.Images {
					appendBlock(role, anthropicContentBlock{Type: "image", Source: map[string]string{"type": "base64", "media_type": img.MediaType, "data": img.Data}})
				}
			}
		case defs.ItemKindToolCall:
			if item.ToolCall == nil {
				continue
			}
			input := item.ToolCall.Arguments
			if len(bytes.TrimSpace(input)) == 0 {
				input = json.RawMessage(`{}`)
			}
			appendBlock("assistant", anthropicContentBlock{
				Type:  "tool_use",
				ID:    item.ToolCall.CallID,
				Name:  item.ToolCall.Name,
				Input: input,
			})
		case defs.ItemKindToolResult:
			if item.ToolResult == nil {
				continue
			}
			appendBlock("user", anthropicContentBlock{
				Type:      "tool_result",
				ToolUseID: item.ToolResult.CallID,
				Content:   item.ToolResult.Output,
				IsError:   item.ToolResult.IsError,
			})
		}
	}
	return messages
}
