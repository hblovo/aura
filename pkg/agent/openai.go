package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/hblovo/aura/pkg/defs"
)

// openAIModelClientImpl 通过标准 OpenAI Chat Completions 协议调用兼容模型服务。
type openAIModelClientImpl struct {
	opt          OpenAIModelClientOpt
	httpClient   *http.Client
	streamClient *http.Client
}

// OpenAIModelClientOpt 是 OpenAI 兼容模型客户端的只读配置。
type OpenAIModelClientOpt struct {
	BaseURL      string
	APIKey       string
	Model        string
	ExtraHeaders map[string]string
	Timeout      time.Duration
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
// 本地模型或无鉴权网关允许 APIKey 为空，此时不发送 Authorization 头。
func NewOpenAIModelClient(opt OpenAIModelClientOpt) (ModelClient, error) {
	if strings.TrimSpace(opt.BaseURL) == "" {
		opt.BaseURL = "https://api.openai.com/v1"
	}
	opt.BaseURL = strings.TrimRight(strings.TrimSpace(opt.BaseURL), "/")
	if strings.TrimSpace(opt.Model) == "" {
		return nil, errors.New("model is required")
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 120 * time.Second
	}
	streamTransport := http.DefaultTransport.(*http.Transport).Clone()
	streamTransport.ResponseHeaderTimeout = opt.Timeout
	return &openAIModelClientImpl{
		opt:          opt,
		httpClient:   &http.Client{Timeout: opt.Timeout},
		streamClient: &http.Client{Transport: streamTransport},
	}, nil
}

type openAIChatRequest struct {
	ReasoningEffort string           `json:"reasoning_effort,omitempty"`
	Model           string           `json:"model"`
	Stream          bool             `json:"stream,omitempty"`
	Messages        []openAIMessage  `json:"messages"`
	Tools           []openAIToolSpec `json:"tools,omitempty"`
}

type openAIMessage struct {
	ReasoningContent string           `json:"reasoning_content,omitempty"`
	Reasoning        string           `json:"reasoning,omitempty"`
	Role             string           `json:"role"`
	Content          any              `json:"content,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
	ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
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
		Message struct {
			Content          string           `json:"content"`
			Reasoning        string           `json:"reasoning"`
			ReasoningContent string           `json:"reasoning_content"`
			ToolCalls        []openAIToolCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (c *openAIModelClientImpl) Complete(ctx context.Context, request ModelRequest) (ModelResponse, error) {
	messages := buildOpenAIMessages(request)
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

	payload := openAIChatRequest{
		Model:    c.opt.Model,
		Messages: messages,
		Tools:    tools,
	}
	payload.ReasoningEffort = defs.GetModelEffort("openai", c.opt.Model, request.ReasoningEffort)
	body, err := json.Marshal(payload)
	if err != nil {
		return ModelResponse{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.opt.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return ModelResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(c.opt.APIKey) != "" {
		req.Header.Set("Authorization", "Bearer "+c.opt.APIKey)
	}
	for k, v := range c.opt.ExtraHeaders {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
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
	reasoning := pickReasoning(msg.ReasoningContent, msg.Reasoning)
	out := ModelResponse{Text: msg.Content, Reasoning: reasoning}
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
	if len(out.ToolCalls) > 0 {
		out.ToolCalls[0].ReasoningContent = reasoning
	}
	return out, nil
}

type openAIStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (c *openAIModelClientImpl) StreamComplete(ctx context.Context, request ModelRequest, onDelta func(delta StreamDelta)) (ModelResponse, error) {
	messages := buildOpenAIMessages(request)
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

	payload := openAIChatRequest{
		Model:    c.opt.Model,
		Stream:   true,
		Messages: messages,
		Tools:    tools,
	}
	payload.ReasoningEffort = defs.GetModelEffort("openai", c.opt.Model, request.ReasoningEffort)
	body, err := json.Marshal(payload)
	if err != nil {
		return ModelResponse{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.opt.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return ModelResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if strings.TrimSpace(c.opt.APIKey) != "" {
		req.Header.Set("Authorization", "Bearer "+c.opt.APIKey)
	}
	for k, v := range c.opt.ExtraHeaders {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := c.streamClient.Do(req)
	if err != nil {
		return ModelResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
		return ModelResponse{}, fmt.Errorf("model api status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	// 若兼容网关忽略 stream:true 直接返回普通 JSON，自动降级按整包解析。
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") && !strings.Contains(ct, "event-stream") {
		respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		if err != nil {
			return ModelResponse{}, err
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
		reasoning := pickReasoning(msg.ReasoningContent, msg.Reasoning)
		if reasoning != "" && onDelta != nil {
			onDelta(StreamDelta{Kind: defs.DeltaKindReasoning, Text: reasoning})
		}
		if msg.Content != "" && onDelta != nil {
			onDelta(StreamDelta{Kind: defs.DeltaKindText, Text: msg.Content})
		}
		out := ModelResponse{Text: msg.Content, Reasoning: reasoning}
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
		if len(out.ToolCalls) > 0 {
			out.ToolCalls[0].ReasoningContent = reasoning
		}
		return out, nil
	}

	type toolAccum struct {
		id   string
		name string
		args strings.Builder
	}
	toolMap := make(map[int]*toolAccum)
	var textBuf strings.Builder
	var reasoningBuf strings.Builder

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk openAIStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return ModelResponse{}, fmt.Errorf("decode sse chunk: %w", err)
		}
		if chunk.Error != nil {
			return ModelResponse{}, errors.New(chunk.Error.Message)
		}
		for _, choice := range chunk.Choices {
			if rDelta := pickReasoning(choice.Delta.ReasoningContent, choice.Delta.Reasoning); rDelta != "" {
				reasoningBuf.WriteString(rDelta)
				if onDelta != nil {
					onDelta(StreamDelta{Kind: defs.DeltaKindReasoning, Text: rDelta})
				}
			}
			if choice.Delta.Content != "" {
				textBuf.WriteString(choice.Delta.Content)
				if onDelta != nil {
					onDelta(StreamDelta{Kind: defs.DeltaKindText, Text: choice.Delta.Content})
				}
			}
			for _, tc := range choice.Delta.ToolCalls {
				acc, ok := toolMap[tc.Index]
				if !ok {
					acc = &toolAccum{}
					toolMap[tc.Index] = acc
				}
				if tc.ID != "" {
					acc.id = tc.ID
				}
				if tc.Function.Name != "" {
					acc.name += tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					acc.args.WriteString(tc.Function.Arguments)
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return ModelResponse{}, err
	}

	out := ModelResponse{Text: textBuf.String(), Reasoning: reasoningBuf.String()}
	if len(toolMap) > 0 {
		indices := make([]int, 0, len(toolMap))
		for idx := range toolMap {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			acc := toolMap[idx]
			rawArgs := strings.TrimSpace(acc.args.String())
			if rawArgs == "" {
				rawArgs = "{}"
			}
			out.ToolCalls = append(out.ToolCalls, &defs.ToolCall{
				CallID:    acc.id,
				Name:      acc.name,
				Arguments: json.RawMessage(rawArgs),
			})
		}
		out.ToolCalls[0].ReasoningContent = reasoningBuf.String()
	}
	return out, nil
}

func pickReasoning(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	return fallback
}

func buildOpenAIMessages(req ModelRequest) []openAIMessage {
	var messages []openAIMessage
	if strings.TrimSpace(req.SystemPrompt) != "" {
		messages = append(messages, openAIMessage{Role: "system", Content: req.SystemPrompt})
	}
	for _, item := range req.History {
		switch item.Kind {
		case defs.ItemKindMessage:
			if item.Message != nil {
				if item.Message.Role == defs.RoleAssistant && strings.TrimSpace(item.Message.Text) == "" && len(item.Message.Attachments) == 0 {
					continue
				}
				var content any = item.Message.GetModelText(req.ConversationID)
				if item.ID == req.ImageItemID && len(req.Images) > 0 {
					parts := []map[string]any{{"type": "text", "text": content}}
					for _, img := range req.Images {
						parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": img.DataURL()}})
					}
					content = parts
				}
				messages = append(messages, openAIMessage{
					Role:    string(item.Message.Role),
					Content: content,
				})
			}
		case defs.ItemKindToolCall:
			if item.ToolCall != nil {
				tc := openAIToolCall{ID: item.ToolCall.CallID, Type: "function"}
				tc.Function.Name = item.ToolCall.Name
				tc.Function.Arguments = string(item.ToolCall.Arguments)
				if len(messages) > 0 && messages[len(messages)-1].Role == "assistant" {
					if item.ToolCall.ReasoningContent != "" {
						messages[len(messages)-1].ReasoningContent = item.ToolCall.ReasoningContent
					}
					messages[len(messages)-1].ToolCalls = append(messages[len(messages)-1].ToolCalls, tc)
				} else {
					messages = append(messages, openAIMessage{
						Role:             "assistant",
						ReasoningContent: item.ToolCall.ReasoningContent,
						ToolCalls:        []openAIToolCall{tc},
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
