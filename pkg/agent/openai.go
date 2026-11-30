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

// openAIModelClientImpl 通过标准 OpenAI Chat Completions 协议调用兼容模型服务。
type openAIModelClientImpl struct {
	opt        OpenAIModelClientOpt
	httpClient *http.Client
}

// OpenAIModelClientOpt 是 OpenAI 兼容模型客户端的只读配置。
type OpenAIModelClientOpt struct {
	BaseURL string
	APIKey  string
	Model   string
	Timeout time.Duration
}

// NewOpenAIModelClientOpt 构造 OpenAI 兼容模型客户端配置。
func NewOpenAIModelClientOpt(baseURL, apiKey, model string) OpenAIModelClientOpt {
	return OpenAIModelClientOpt{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Model:   model,
		Timeout: 120 * time.Second,
	}
}

// NewOpenAIModelClient 创建 OpenAI 兼容模型客户端。
func NewOpenAIModelClient(opt OpenAIModelClientOpt) (ModelClient, error) {
	if strings.TrimSpace(opt.BaseURL) == "" {
		opt.BaseURL = "https://api.openai.com/v1"
	}
	if strings.TrimSpace(opt.APIKey) == "" {
		return nil, errors.New("api key is required")
	}
	if strings.TrimSpace(opt.Model) == "" {
		return nil, errors.New("model is required")
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 120 * time.Second
	}
	return &openAIModelClientImpl{
		opt:        opt,
		httpClient: &http.Client{Timeout: opt.Timeout},
	}, nil
}

type openAIChatRequest struct {
	Model    string           `json:"model"`
	Messages []openAIMessage  `json:"messages"`
	Tools    []openAIToolSpec `json:"tools,omitempty"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAIToolSpec struct {
	Type     string             `json:"type"`
	Function openAIToolFunction `json:"function"`
}

type openAIToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIChatResponse struct {
	Choices []struct {
		Message openAIMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (c *openAIModelClientImpl) Complete(ctx context.Context, request ModelRequest) (ModelResponse, error) {
	messages := buildOpenAIMessages(request.SystemPrompt, request.History)
	tools := make([]openAIToolSpec, 0, len(request.Tools))
	for _, t := range request.Tools {
		tools = append(tools, openAIToolSpec{
			Type: "function",
			Function: openAIToolFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			},
		})
	}

	body, err := json.Marshal(openAIChatRequest{
		Model:    c.opt.Model,
		Messages: messages,
		Tools:    tools,
	})
	if err != nil {
		return ModelResponse{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.opt.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return ModelResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.opt.APIKey)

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
		return ModelResponse{}, fmt.Errorf("model api status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed openAIChatResponse
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return ModelResponse{}, err
	}
	if parsed.Error != nil {
		return ModelResponse{}, errors.New(parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return ModelResponse{}, errors.New("model returned empty choices")
	}

	msg := parsed.Choices[0].Message
	out := ModelResponse{Text: msg.Content}
	for _, tc := range msg.ToolCalls {
		args := json.RawMessage(tc.Function.Arguments)
		if len(bytes.TrimSpace(args)) == 0 {
			args = json.RawMessage(`{}`)
		}
		out.ToolCalls = append(out.ToolCalls, &defs.ToolCall{
			CallID:    tc.ID,
			Name:      tc.Function.Name,
			Arguments: args,
		})
	}
	return out, nil
}

func buildOpenAIMessages(systemPrompt string, history []*defs.Item) []openAIMessage {
	var messages []openAIMessage
	if strings.TrimSpace(systemPrompt) != "" {
		messages = append(messages, openAIMessage{Role: "system", Content: systemPrompt})
	}
	for _, item := range history {
		switch item.Kind {
		case defs.ItemKindMessage:
			if item.Message != nil {
				messages = append(messages, openAIMessage{
					Role:    string(item.Message.Role),
					Content: item.Message.Text,
				})
			}
		case defs.ItemKindToolCall:
			if item.ToolCall != nil {
				tc := openAIToolCall{ID: item.ToolCall.CallID, Type: "function"}
				tc.Function.Name = item.ToolCall.Name
				tc.Function.Arguments = string(item.ToolCall.Arguments)
				if len(messages) > 0 && messages[len(messages)-1].Role == "assistant" {
					messages[len(messages)-1].ToolCalls = append(messages[len(messages)-1].ToolCalls, tc)
				} else {
					messages = append(messages, openAIMessage{
						Role:      "assistant",
						ToolCalls: []openAIToolCall{tc},
					})
				}
			}
		case defs.ItemKindToolResult:
			if item.ToolResult != nil {
				messages = append(messages, openAIMessage{
					Role:       "tool",
					ToolCallID: item.ToolResult.CallID,
					Content:    item.ToolResult.Output,
				})
			}
		}
	}
	return messages
}
