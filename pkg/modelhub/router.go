package modelhub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
)

type resolvedRouteCandidate struct {
	providerID string
	presetID   string
	model      string
	client     agent.ModelClient
}

// failoverModelClient 按顺序尝试路由组内的候选模型，上游出错时自动切换到下一顺位。
type failoverModelClient struct {
	candidates []resolvedRouteCandidate
	onSuccess  func(state LastRoutingState)
}

func (f *failoverModelClient) Complete(ctx context.Context, req agent.ModelRequest) (agent.ModelResponse, error) {
	if len(f.candidates) == 0 {
		return agent.ModelResponse{}, errors.New("route group has no available candidates")
	}
	var errs []string
	for idx, cand := range f.candidates {
		if err := ctx.Err(); err != nil {
			return agent.ModelResponse{}, err
		}
		resp, err := cand.client.Complete(ctx, req)
		if err == nil {
			if f.onSuccess != nil {
				f.onSuccess(LastRoutingState{
					ProviderID:   cand.providerID,
					PresetID:     cand.presetID,
					Model:        cand.model,
					UsedFallback: idx > 0,
					Attempts:     idx + 1,
					UpdatedAt:    time.Now().UnixMilli(),
				})
			}
			return resp, nil
		}
		// 调用方主动取消时立即停止容灾重试。
		if ctx.Err() != nil {
			return agent.ModelResponse{}, ctx.Err()
		}
		errs = append(errs, fmt.Sprintf("%s/%s: %v", cand.providerID, cand.model, err))
	}
	return agent.ModelResponse{}, fmt.Errorf("all %d route targets failed: %s", len(f.candidates), strings.Join(errs, " | "))
}

func (f *failoverModelClient) StreamComplete(ctx context.Context, req agent.ModelRequest, onDelta func(delta agent.StreamDelta)) (agent.ModelResponse, error) {
	if len(f.candidates) == 0 {
		return agent.ModelResponse{}, errors.New("route group has no available candidates")
	}
	var errs []string
	for idx, cand := range f.candidates {
		if err := ctx.Err(); err != nil {
			return agent.ModelResponse{}, err
		}
		emitted := false
		var (
			resp agent.ModelResponse
			err  error
		)
		if streamer, ok := cand.client.(agent.StreamingModelClient); ok {
			resp, err = streamer.StreamComplete(ctx, req, func(delta agent.StreamDelta) {
				if delta.Text != "" {
					emitted = true
					if onDelta != nil {
						onDelta(delta)
					}
				}
			})
		} else {
			resp, err = cand.client.Complete(ctx, req)
			if err == nil && onDelta != nil {
				if resp.Reasoning != "" {
					emitted = true
					onDelta(agent.StreamDelta{Kind: defs.DeltaKindReasoning, Text: resp.Reasoning})
				}
				if resp.Text != "" {
					emitted = true
					onDelta(agent.StreamDelta{Kind: defs.DeltaKindText, Text: resp.Text})
				}
			}
		}
		if err == nil {
			if f.onSuccess != nil {
				f.onSuccess(LastRoutingState{
					ProviderID:   cand.providerID,
					PresetID:     cand.presetID,
					Model:        cand.model,
					UsedFallback: idx > 0,
					Attempts:     idx + 1,
					UpdatedAt:    time.Now().UnixMilli(),
				})
			}
			return resp, nil
		}
		// 已经向客户端推送过部分流式文本时不再隐式切去其他模型拼接，直接报告中断错误。
		if ctx.Err() != nil || emitted {
			return agent.ModelResponse{}, err
		}
		errs = append(errs, fmt.Sprintf("%s/%s: %v", cand.providerID, cand.model, err))
	}
	return agent.ModelResponse{}, fmt.Errorf("all %d route targets failed: %s", len(f.candidates), strings.Join(errs, " | "))
}
