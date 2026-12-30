package appserver

import (
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/runtime"
	"github.com/hblovo/aura/pkg/session"
)

func getModels(choices []harness.ModelChoice) object {
	data := []object{}
	for _, c := range choices {
		key := modelKey(c.Engine, c.Target)
		name := "引擎默认"
		if c.Engine == harness.IDBuiltin {
			name = "跟随模型星系"
		}
		efforts := []object{}
		effort := "medium"
		if c.Target != nil {
			name = c.Target.Model
			for _, e := range defs.GetEffortChoices(c.Protocol, name) {
				efforts = append(efforts, object{"reasoningEffort": e.Value, "description": e.Label})
			}
			if len(efforts) > 0 {
				effort = defs.GetModelEffort(c.Protocol, name, defs.ReasoningEffortMedium)
			}
		}
		if len(efforts) == 0 {
			efforts = append(efforts, object{"reasoningEffort": "medium", "description": "默认"})
		}
		data = append(data, object{"id": key, "model": key, "displayName": c.EngineName + " · " + name + " · " + c.Source, "description": c.Source, "isDefault": key == "builtin/default", "hidden": false, "defaultReasoningEffort": effort, "supportedReasoningEfforts": efforts, "inputModalities": []string{"text"}})
	}
	return object{"data": data, "nextCursor": nil}
}

func getItem(it *defs.Item) object {
	if it == nil {
		return nil
	}
	if m := it.Message; m != nil {
		if m.Role == defs.RoleUser {
			return object{"id": it.ID, "type": "userMessage", "content": []object{{"type": "text", "text": m.Text, "text_elements": []object{}}}}
		}
		if m.Role == defs.RoleAssistant {
			return object{"id": it.ID, "type": "agentMessage", "text": m.Text}
		}
	}
	if call := it.ToolCall; call != nil {
		return object{"type": "dynamicToolCall", "id": call.CallID, "tool": call.Name, "arguments": call.Arguments, "status": "inProgress"}
	}
	if it.ContextSummary != nil {
		return object{"id": it.ID, "type": "contextCompaction"}
	}
	return nil
}

func completeTool(item object, result *defs.ToolResult) {
	item["success"] = !result.IsError
	item["status"] = "completed"
	if result.IsError {
		item["status"] = "failed"
	}
	item["contentItems"] = []object{{"type": "inputText", "text": result.Output}}
}

func getTurn(t defs.TurnRecord, items []object) object {
	var problem object
	status := string(t.Status)
	if t.Status == defs.TurnStatusRunning {
		status = "inProgress"
	}
	if t.Status == defs.TurnStatusFailed {
		problem = object{"message": t.Error, "codexErrorInfo": nil, "additionalDetails": nil}
	}
	return object{"id": t.TurnID, "status": status, "items": items, "error": problem, "startedAt": t.StartedAt / 1000}
}

func (s *AppServer) getThread(conv runtime.ConversationSummary, snap session.Snapshot) object {
	status := object{"type": "idle"}
	if snap.ActiveTurnID != "" || conv.Status == session.StatusRunning {
		status = object{"type": "active", "activeFlags": []string{}}
	}
	groups := map[defs.TurnID][]object{}
	preview := conv.Title
	tools := map[defs.TurnID]map[string]object{}
	for _, it := range append(snap.Items, snap.DraftItems...) {
		if result := it.ToolResult; result != nil {
			if call := tools[it.TurnID][result.CallID]; call != nil {
				completeTool(call, result)
			}
		}
		if item := getItem(it); item != nil {
			if call := it.ToolCall; call != nil {
				if tools[it.TurnID] == nil {
					tools[it.TurnID] = map[string]object{}
				}
				tools[it.TurnID][call.CallID] = item
			}
			if preview == "新对话" && it.Message != nil && it.Message.Role == defs.RoleUser {
				preview = it.Message.Text
			}
			groups[it.TurnID] = append(groups[it.TurnID], item)
		}
	}
	turns := []object{}
	updated := conv.CreatedAt
	for _, t := range snap.Turns {
		items := groups[t.TurnID]
		if items == nil {
			items = []object{}
		}
		turns = append(turns, getTurn(t, items))
		updated = max(updated, t.UpdatedAt)
	}
	return object{"id": conv.ID, "sessionId": conv.RootSessionID, "preview": preview, "name": conv.Title, "modelProvider": "aura", "createdAt": conv.CreatedAt / 1000, "updatedAt": updated / 1000, "status": status, "cwd": s.catalog.Workspace, "cliVersion": "1.0.0", "source": "appServer", "ephemeral": false, "projectId": nil, "turns": turns}
}
