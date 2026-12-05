package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hblovo/aura/pkg/defs"
)

const defaultGeminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// geminiModelClientImpl 通过原生 Google Gemini generateContent API 调用 Gemini 系列模型。
type geminiModelClientImpl struct {
	opt        GeminiModelClientOpt
	httpClient *http.Client
}

// GeminiModelClientOpt 是 Gemini 原生客户端的只读配置。
type GeminiModelClientOpt struct {
	BaseURL string
	APIKey  string
	Model   string
	Timeout time.Duration
}

// NewGeminiModelClientOpt 构造 Gemini 原生客户端配置。
func NewGeminiModelClientOpt(baseURL, apiKey, model string) GeminiModelClientOpt {
	return GeminiModelClientOpt{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Model:   model,
		Timeout: 120 * time.Second,
	}
}

// NewGeminiModelClient 创建 Google Gemini 原生客户端。
func NewGeminiModelClient(opt GeminiModelClientOpt) (ModelClient, error) {
	if strings.TrimSpace(opt.BaseURL) == "" {
		opt.BaseURL = defaultGeminiBaseURL
	}
	opt.BaseURL = strings.TrimRight(strings.TrimSpace(opt.BaseURL), "/")
	if strings.TrimSpace(opt.Model) == "" {
		return nil, errors.New("model is required")
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 120 * time.Second
	}
	return &geminiModelClientImpl{
		opt:        opt,
		httpClient: &http.Client{Timeout: opt.Timeout},
	}, nil
}

type geminiRequest struct {
	GenerationConfig  *geminiGenerationConfig `json:"generationConfig,omitempty"`
	SystemInstruction *geminiContent          `json:"systemInstruction,omitempty"`
	Contents          []geminiContent         `json:"contents"`
	Tools             []geminiToolSet         `json:"tools,omitempty"`
}

type geminiGenerationConfig struct {
	ThinkingConfig struct {
		Level  string `json:"thinkingLevel,omitempty"`
		Budget int    `json:"thinkingBudget,omitempty"`
	} `json:"thinkingConfig"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	InlineData       map[string]string       `json:"inlineData,omitempty"`
	Text             string                  `json:"text,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiFunctionCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type geminiFunctionResponse struct {
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiToolSet struct {
	FunctionDeclarations []geminiFunctionDecl `json:"functionDeclarations"`
}

type geminiFunctionDecl struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type geminiResponse struct {
	Candidates []struct {
		Content geminiContent `json:"content"`
	} `json:"candidates"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (c *geminiModelClientImpl) Complete(ctx context.Context, request ModelRequest) (ModelResponse, error) {
	payload := geminiRequest{
		Contents: buildGeminiContents(request),
	}
	if effort := defs.GetModelEffort("gemini", c.opt.Model, request.ReasoningEffort); effort != "" {
		payload.GenerationConfig = &geminiGenerationConfig{}
		if budget, err := strconv.Atoi(effort); err == nil {
			payload.GenerationConfig.ThinkingConfig.Budget = budget
		} else {
			payload.GenerationConfig.ThinkingConfig.Level = strings.ToUpper(effort)
		}
	}
	if strings.TrimSpace(request.SystemPrompt) != "" {
		payload.SystemInstruction = &geminiContent{
			Parts: []geminiPart{{Text: strings.TrimSpace(request.SystemPrompt)}},
		}
	}
	if len(request.Tools) > 0 {
		decls := make([]geminiFunctionDecl, 0, len(request.Tools))
		for _, t := range request.Tools {
			decls = append(decls, geminiFunctionDecl{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			})
		}
		payload.Tools = []geminiToolSet{{FunctionDeclarations: decls}}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return ModelResponse{}, err
	}

	modelName := strings.TrimPrefix(strings.TrimSpace(c.opt.Model), "models/")
	endpoint := fmt.Sprintf("%s/models/%s:generateContent", c.opt.BaseURL, url.PathEscape(modelName))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return ModelResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(c.opt.APIKey) != "" {
		req.Header.Set("x-goog-api-key", c.opt.APIKey)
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
		return ModelResponse{}, fmt.Errorf("gemini api status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed geminiResponse
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return ModelResponse{}, err
	}
	if parsed.Error != nil {
		return ModelResponse{}, errors.New(parsed.Error.Message)
	}
	if len(parsed.Candidates) == 0 {
		return ModelResponse{}, errors.New("gemini returned empty candidates")
	}

	var out ModelResponse
	var textParts []string
	for _, part := range parsed.Candidates[0].Content.Parts {
		if part.Text != "" {
			textParts = append(textParts, part.Text)
		}
		if part.FunctionCall != nil {
			args := part.FunctionCall.Args
			if len(bytes.TrimSpace(args)) == 0 {
				args = json.RawMessage(`{}`)
			}
			out.ToolCalls = append(out.ToolCalls, &defs.ToolCall{
				CallID:    defs.NewID("call"),
				Name:      part.FunctionCall.Name,
				Arguments: args,
			})
		}
	}
	out.Text = strings.Join(textParts, "\n")
	return out, nil
}

func buildGeminiContents(req ModelRequest) []geminiContent {
	var contents []geminiContent
	appendPart := func(role string, part geminiPart) {
		if len(contents) > 0 && contents[len(contents)-1].Role == role {
			contents[len(contents)-1].Parts = append(contents[len(contents)-1].Parts, part)
			return
		}
		contents = append(contents, geminiContent{
			Role:  role,
			Parts: []geminiPart{part},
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
				role = "model"
			}
			appendPart(role, geminiPart{Text: item.Message.GetModelText(req.ConversationID)})
			if item.ID == req.ImageItemID {
				for _, img := range req.Images {
					appendPart(role, geminiPart{InlineData: map[string]string{"mimeType": img.MediaType, "data": img.Data}})
				}
			}
		case defs.ItemKindToolCall:
			if item.ToolCall == nil {
				continue
			}
			args := item.ToolCall.Arguments
			if len(bytes.TrimSpace(args)) == 0 {
				args = json.RawMessage(`{}`)
			}
			appendPart("model", geminiPart{
				FunctionCall: &geminiFunctionCall{
					Name: item.ToolCall.Name,
					Args: args,
				},
			})
		case defs.ItemKindToolResult:
			if item.ToolResult == nil {
				continue
			}
			appendPart("user", geminiPart{
				FunctionResponse: &geminiFunctionResponse{
					Name: item.ToolResult.Name,
					Response: map[string]any{
						"output":   item.ToolResult.Output,
						"is_error": item.ToolResult.IsError,
					},
				},
			})
		}
	}
	return contents
}
