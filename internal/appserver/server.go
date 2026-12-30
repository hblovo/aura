// Package appserver 将 Codex 的本机 stdio 协议接到已运行的 Aura 服务。
package appserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/modelhub"
	"github.com/hblovo/aura/pkg/runtime"
	"github.com/hblovo/aura/pkg/session"
)

type AppServer struct {
	base          string
	token         string
	trace         io.Writer
	catalog       harness.ModelCatalog
	output        *json.Encoder
	tasks         sync.WaitGroup
	events        chan threadEvent
	subscriptions map[string]*websocket.Conn
	approvals     map[string]string
	streaming     map[defs.ItemID]defs.TurnID
	tools         map[defs.TurnID]map[string]object
	pending       map[string]startRequest
}
type AppServerOpt struct {
	URL   string
	Token string
	Trace io.Writer
}

func NewAppServer(opt AppServerOpt) (*AppServer, error) {
	u, err := url.Parse(opt.URL)
	if err != nil {
		return nil, err
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !ip.Unmap().IsLoopback() || u.Scheme != "http" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("AURA_URL 必须使用本机回环 IP，例如 http://127.0.0.1:8790")
	}
	return &AppServer{base: "http://" + u.Host + "/api/v1/", token: opt.Token, trace: opt.Trace, events: make(chan threadEvent, 128), subscriptions: map[string]*websocket.Conn{}, pending: map[string]startRequest{}, streaming: map[defs.ItemID]defs.TurnID{}, tools: map[defs.TurnID]map[string]object{}, approvals: map[string]string{}}, nil
}

// Run 串行处理请求和各对话订阅事件。断开客户端只释放订阅，已提交的任务继续在 Aura 运行。
func (s *AppServer) Run(ctx context.Context, input io.ReadCloser, output io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	s.output = json.NewEncoder(output)
	defer func() {
		cancel()
		input.Close()
		for _, c := range s.subscriptions {
			c.CloseNow()
		}
		s.tasks.Wait()
	}()
	lines := make(chan []byte)
	end := make(chan error, 1)
	s.tasks.Go(func() {
		decoder := json.NewDecoder(input)
		for {
			var line json.RawMessage
			if err := decoder.Decode(&line); err != nil {
				if errors.Is(err, io.EOF) || websocket.CloseStatus(err) == websocket.StatusNormalClosure || websocket.CloseStatus(err) == websocket.StatusNoStatusRcvd {
					err = nil
				}
				end <- err
				return
			}
			select {
			case lines <- line:
			case <-ctx.Done():
				return
			}
		}
	})
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-end:
			return err
		case line := <-lines:
			var req request
			if err := json.Unmarshal(line, &req); err != nil {
				if err := s.reply(nil, nil, err); err != nil {
					return err
				}
				continue
			}
			if req.ID == nil {
				if req.Method == "initialized" && s.catalog.Workspace != "" {
					if dir := os.Getenv("AURA_DESKTOP_HANDSHAKE"); dir != "" {
						if f, err := os.OpenFile(filepath.Join(dir, "ready"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); err == nil {
							f.Close()
						}
					}
				}
				continue
			}
			if s.trace != nil {
				fmt.Fprintf(s.trace, "%q\n", req.Method)
			}
			if req.Method == "" {
				var id string
				if json.Unmarshal(req.ID, &id) == nil && s.approvals[id] != "" {
					var decision struct{ Decision string }
					_ = json.Unmarshal(req.Result, &decision)
					err := s.api(ctx, "POST", s.approvals[id], object{"approved": decision.Decision == "accept"}, nil)
					if err != nil {
						return err
					}
					delete(s.approvals, id)
				}
				continue
			}
			res, err := s.handleRequest(ctx, req)
			if errors.Is(err, errAwaitTurn) {
				continue
			}
			if err := s.reply(req.ID, res, err); err != nil {
				return err
			}
			if err == nil && (req.Method == "thread/start" || req.Method == "thread/fork") {
				if err := s.notify("thread/started", object{"thread": res["thread"]}); err != nil {
					return err
				}
			}
		case event := <-s.events:
			if s.subscriptions[event.id] != event.conn {
				continue
			}
			if event.err != nil {
				return fmt.Errorf("Aura 订阅断开，请重新连接以核对对话状态: %w", event.err)
			}
			if err := s.handleEvent(event); err != nil {
				return err
			}
		}
	}
}

type object = map[string]any
type request struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
	Result json.RawMessage
}
type startRequest struct {
	rpcID    json.RawMessage
	clientID string
}

// threadEvent 由对应 Aura 会话的读取循环在收到增量或连接中断时发送。
type threadEvent struct {
	id    string
	conn  *websocket.Conn
	event session.SessionEvent
	err   error
}

var errAwaitTurn = errors.New("awaiting turn_started")
var errUnsupported = errors.New("unsupported method")

func (s *AppServer) reply(id json.RawMessage, result object, err error) error {
	msg := object{"id": id}
	if err == nil {
		msg["result"] = result
	} else {
		code := -32602
		if errors.Is(err, errUnsupported) {
			code = -32601
		}
		msg["error"] = object{"code": code, "message": err.Error()}
	}
	return s.output.Encode(msg)
}
func (s *AppServer) notify(method string, params object) error {
	switch method {
	case "item/started":
		params["startedAtMs"] = time.Now().UnixMilli()
	case "item/completed":
		params["completedAtMs"] = time.Now().UnixMilli()
	}
	return s.output.Encode(object{"method": method, "params": params})
}

// 本机端点不跟随重定向，访问令牌只随请求头发给指定运行时。
var client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (s *AppServer) api(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var problem struct{ Error string }
		_ = json.NewDecoder(resp.Body).Decode(&problem)
		return fmt.Errorf("Aura %s: %s", resp.Status, problem.Error)
	}
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (s *AppServer) GetWorkspace(ctx context.Context) (string, error) {
	var catalog harness.ModelCatalog
	if err := s.api(ctx, "GET", "model-choices", nil, &catalog); err != nil {
		return "", err
	}
	if catalog.Workspace == "" || len(catalog.Choices) == 0 {
		return "", errors.New("Aura 未返回可用工作区或模型目录")
	}
	s.catalog = catalog
	return catalog.Workspace, nil
}

func (s *AppServer) handleRequest(ctx context.Context, r request) (object, error) {
	var p struct {
		ThreadID, TurnID, LastTurnID, ExpectedTurnID, Model, Cwd, Name, Effort, SearchTerm string
		IncludeTurns, Archived, Ephemeral                                                  bool
		Input                                                                              []struct{ Type, Text string }
	}
	if len(r.Params) > 0 {
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
	}
	switch r.Method {
	case "initialize":
		if _, err := s.GetWorkspace(ctx); err != nil {
			return nil, err
		}
		platform := goruntime.GOOS
		if platform == "darwin" {
			platform = "macos"
		}
		home := os.Getenv("CODEX_HOME")
		if home == "" {
			dir, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			home = filepath.Join(dir, ".codex")
		}
		return object{"userAgent": "aura/1.0", "codexHome": home, "platformFamily": "unix", "platformOs": platform}, nil
	case "model/list":
		if _, err := s.GetWorkspace(ctx); err != nil {
			return nil, err
		}
		return getModels(s.catalog.Choices), nil
	case "account/read":
		return object{"account": nil, "requiresOpenaiAuth": false}, nil
	case "config/read":
		return object{"config": object{"model": "builtin/default", "model_provider": "aura", "model_providers": object{"aura": object{"name": "Aura"}}, "approval_policy": "on-request"}, "origins": object{}, "layers": []object{}}, nil
	case "configRequirements/read":
		return object{"requirements": nil}, nil
	case "skills/list", "mcpServerStatus/list", "experimentalFeature/list", "app/list", "collaborationMode/list", "plugin/list", "hooks/list":
		return object{"data": []object{}, "nextCursor": nil, "marketplaces": []object{}, "marketplaceLoadErrors": []object{}}, nil
	case "thread/loaded/list":
		ids := []string{}
		for id := range s.subscriptions {
			ids = append(ids, id)
		}
		return object{"data": ids, "nextCursor": nil}, nil
	case "thread/list":
		data := []object{}
		if !p.Archived {
			var list struct{ Conversations []runtime.ConversationSummary }
			if err := s.api(ctx, "GET", "conversations?q="+url.QueryEscape(p.SearchTerm), nil, &list); err != nil {
				return nil, err
			}
			for _, conv := range list.Conversations {
				data = append(data, s.getThread(conv, session.Snapshot{}))
			}
		}
		return object{"data": data, "nextCursor": nil}, nil
	case "thread/start", "thread/fork", "thread/resume", "thread/read", "thread/name/set", "thread/unsubscribe", "thread/compact/start", "turn/start", "turn/steer", "turn/interrupt":
	default:
		return nil, fmt.Errorf("%w: %s", errUnsupported, r.Method)
	}
	if p.Cwd != "" && (r.Method == "thread/start" || r.Method == "turn/start" || r.Method == "thread/fork") {
		root, err := filepath.EvalSymlinks(p.Cwd)
		if err != nil || root != s.catalog.Workspace {
			return nil, fmt.Errorf("此 Aura 运行时的工作目录是 %s，请在该目录打开对话", s.catalog.Workspace)
		}
	}
	if p.Ephemeral {
		return nil, errors.New("Aura 暂不支持临时线程")
	}
	id := p.ThreadID
	if r.Method != "thread/start" && (!strings.HasPrefix(id, "conv_") || strings.ContainsAny(id, "/\\?#%")) {
		return nil, errors.New("无效的 Aura 对话 ID")
	}
	path := "conversations/" + id
	switch r.Method {
	case "thread/unsubscribe":
		if _, ok := s.pending[id]; ok {
			return nil, errors.New("正在等待本轮启动")
		}
		if c := s.subscriptions[id]; c != nil {
			delete(s.subscriptions, id)
			c.CloseNow()
		}
		return object{"status": "unsubscribed"}, nil
	case "thread/name/set":
		return object{}, s.api(ctx, "PATCH", path, object{"title": p.Name}, nil)
	case "thread/compact/start":
		return object{}, s.api(ctx, "POST", path+"/compact", nil, nil)
	case "turn/interrupt":
		if p.TurnID == "" {
			return nil, errors.New("缺少中断轮次")
		}
		return object{}, s.api(ctx, "POST", path+"/interrupt?turn_id="+url.QueryEscape(p.TurnID), nil, nil)
	}
	var selected *harness.ModelChoice
	if p.Model != "" || r.Method == "thread/start" {
		if p.Model == "" {
			p.Model = "builtin/default"
		}
		for _, c := range s.catalog.Choices {
			if modelKey(c.Engine, c.Target) == p.Model {
				selected = &c
				break
			}
		}
		if selected == nil {
			return nil, errors.New("该模型不可用，请刷新 Aura 模型目录")
		}
	}
	if r.Method == "turn/start" || r.Method == "turn/steer" {
		var parts []string
		for _, in := range p.Input {
			if in.Type != "text" {
				return nil, fmt.Errorf("暂不支持 %s 输入，请在 Aura Web 中发送", in.Type)
			}
			parts = append(parts, in.Text)
		}
		text := strings.Join(parts, "\n")
		if strings.TrimSpace(text) == "" {
			return nil, errors.New("请填写消息")
		}
		if r.Method == "turn/steer" {
			return object{"turnId": p.ExpectedTurnID}, s.api(ctx, "POST", path+"/messages", object{"text": text, "mode": "steer", "expected_turn_id": p.ExpectedTurnID}, nil)
		}
		if _, waiting := s.pending[id]; waiting {
			return nil, errors.New("正在等待本轮启动")
		}
		if s.subscriptions[id] == nil {
			if _, err := s.follow(ctx, id); err != nil {
				return nil, err
			}
		}
		if selected != nil {
			if err := s.api(ctx, "PUT", path+"/execution", object{"harness_id": selected.Engine, "model_target": selected.Target}, nil); err != nil {
				return nil, err
			}
		}
		clientID := defs.NewID("app")
		body := object{"text": text, "mode": "normal", "reasoning_effort": p.Effort, "client_request_id": clientID, "expected_turn_id": ""}
		if selected != nil {
			body["expected_harness_id"], body["expected_model_target"] = selected.Engine, selected.Target
		}
		if err := s.api(ctx, "POST", path+"/messages", body, nil); err != nil {
			return nil, err
		}
		s.pending[id] = startRequest{r.ID, clientID}
		return nil, errAwaitTurn
	}
	var conv runtime.ConversationSummary
	switch r.Method {
	case "thread/start":
		if err := s.api(ctx, "POST", "conversations", object{"harness_id": selected.Engine, "model_target": selected.Target}, &conv); err != nil {
			return nil, err
		}
	case "thread/fork":
		through := p.LastTurnID
		if through == "" {
			var snap session.Snapshot
			if err := s.api(ctx, "GET", path, nil, &snap); err != nil {
				return nil, err
			}
			for _, turn := range snap.Turns {
				if turn.Status != defs.TurnStatusRunning {
					through = string(turn.TurnID)
				}
			}
		}
		if err := s.api(ctx, "POST", path+"/branches", object{"through_turn_id": through}, &conv); err != nil {
			return nil, err
		}
	default:
		var list struct{ Conversations []runtime.ConversationSummary }
		if err := s.api(ctx, "GET", "conversations?q="+id, nil, &list); err != nil {
			return nil, err
		}
		for _, c := range list.Conversations {
			if string(c.ID) == id {
				conv = c
				break
			}
		}
		if conv.ID == "" {
			return nil, errors.New("找不到这条 Aura 对话")
		}
	}
	id = string(conv.ID)
	var snap session.Snapshot
	var err error
	if r.Method == "thread/read" {
		if p.IncludeTurns {
			err = s.api(ctx, "GET", path, nil, &snap)
		}
	} else {
		snap, err = s.follow(ctx, id)
	}
	if err != nil {
		return nil, err
	}
	thread := s.getThread(conv, snap)
	if r.Method == "thread/read" {
		return object{"thread": thread}, nil
	}
	return object{"thread": thread, "cwd": s.catalog.Workspace, "model": modelKey(conv.HarnessID, conv.ModelTarget), "modelProvider": "aura", "approvalPolicy": "on-request", "approvalsReviewer": "user", "sandbox": object{"type": "dangerFullAccess"}}, nil
}

func modelKey(engine harness.ID, target *modelhub.RouteTarget) string {
	if target == nil {
		return string(engine) + "/default"
	}
	return string(engine) + "/" + url.PathEscape(target.ProviderID) + "/" + target.Model
}

// follow 用同一订阅的首帧作为恢复快照，避免先取历史再订阅漏掉中间的事件。
func (s *AppServer) follow(ctx context.Context, id string) (session.Snapshot, error) {
	setup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	headers := http.Header{}
	if s.token != "" {
		headers.Set("Authorization", "Bearer "+s.token)
	}
	c, _, err := websocket.Dial(setup, "ws"+strings.TrimPrefix(s.base, "http")+"ws?conversation_id="+url.QueryEscape(id), &websocket.DialOptions{HTTPClient: client, HTTPHeader: headers})
	if err != nil {
		return session.Snapshot{}, err
	}
	c.SetReadLimit(64 << 20)
	_, first, err := c.Read(setup)
	var ev session.SessionEvent
	if err != nil || json.Unmarshal(first, &ev) != nil || ev.Snapshot == nil || string(ev.Snapshot.ConversationID) != id {
		c.CloseNow()
		return session.Snapshot{}, errors.New("无法恢复 Aura 对话快照")
	}
	if old := s.subscriptions[id]; old != nil {
		old.CloseNow()
	}
	s.subscriptions[id] = c
	if turnID := ev.Snapshot.ActiveTurnID; turnID != "" {
		calls := map[string]object{}
		for _, it := range ev.Snapshot.Items {
			if it.TurnID != turnID {
				continue
			}
			if it.ToolCall != nil {
				calls[it.ToolCall.CallID] = getItem(it)
			}
			if it.ToolResult != nil {
				delete(calls, it.ToolResult.CallID)
			}
		}
		s.tools[turnID] = calls
		for _, it := range ev.Snapshot.DraftItems {
			s.streaming[it.ID] = turnID
		}
	}
	s.tasks.Go(func() {
		for _, a := range ev.Snapshot.PendingApprovals {
			select {
			case s.events <- threadEvent{id: id, conn: c, event: session.SessionEvent{Type: session.EventApprovalRequested, TurnID: ev.Snapshot.ActiveTurnID, Approval: a}}:
			case <-ctx.Done():
				return
			}
		}
		defer c.CloseNow()
		for {
			_, data, err := c.Read(ctx)
			event := threadEvent{id: id, conn: c}
			if err == nil {
				err = json.Unmarshal(data, &event.event)
			}
			event.err = err
			select {
			case s.events <- event:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	})
	return *ev.Snapshot, nil
}

func (s *AppServer) handleEvent(event threadEvent) error {
	id, ev := event.id, event.event
	params := object{"threadId": id, "turnId": ev.TurnID}
	switch ev.Type {
	case session.EventTurnStarted, session.EventTurnFinished:
		if ev.Turn == nil {
			return errors.New("缺少轮次记录")
		}
		turn := getTurn(*ev.Turn, []object{})
		method := "turn/completed"
		if ev.Type == session.EventTurnFinished {
			delete(s.tools, ev.TurnID)
			for item, turnID := range s.streaming {
				if turnID == ev.TurnID {
					delete(s.streaming, item)
				}
			}
		}
		if ev.Type == session.EventTurnStarted {
			method = "turn/started"
			if req, ok := s.pending[id]; ok && req.clientID == ev.Turn.ClientRequestID {
				delete(s.pending, id)
				if err := s.reply(req.rpcID, object{"turn": turn}, nil); err != nil {
					return err
				}
			}
		}
		return s.notify(method, object{"threadId": id, "turn": turn})
	case session.EventItemDelta:
		if ev.DeltaKind == defs.DeltaKindReasoning {
			return nil
		}
		if s.streaming[ev.ItemID] == "" {
			s.streaming[ev.ItemID] = ev.TurnID
			params["item"] = object{"type": "agentMessage", "id": ev.ItemID, "text": ""}
			if err := s.notify("item/started", params); err != nil {
				return err
			}
			delete(params, "item")
		}
		params["itemId"], params["delta"] = ev.ItemID, ev.Delta
		return s.notify("item/agentMessage/delta", params)
	case session.EventItemAdded:
		if ev.Item == nil {
			return errors.New("缺少消息记录")
		}
		if res := ev.Item.ToolResult; res != nil {
			call := s.tools[ev.TurnID][res.CallID]
			if call == nil {
				return nil
			}
			completeTool(call, res)
			params["item"] = call
			delete(s.tools[ev.TurnID], res.CallID)
			return s.notify("item/completed", params)
		}
		item := getItem(ev.Item)
		if item == nil {
			return nil
		}
		params["item"] = item
		if call := ev.Item.ToolCall; call != nil {
			if s.tools[ev.TurnID] == nil {
				s.tools[ev.TurnID] = map[string]object{}
			}
			s.tools[ev.TurnID][call.CallID] = item
			return s.notify("item/started", params)
		}
		if s.streaming[ev.Item.ID] == "" {
			if err := s.notify("item/started", params); err != nil {
				return err
			}
		}
		delete(s.streaming, ev.Item.ID)
		return s.notify("item/completed", params)
	case session.EventApprovalRequested:
		a := ev.Approval
		if a == nil {
			return errors.New("缺少审批详情")
		}
		params["itemId"], params["reason"], params["command"], params["cwd"] = a.CallID, a.Reason, a.Summary, s.catalog.Workspace
		params["availableDecisions"] = []string{"accept", "decline"}
		s.approvals[a.ID] = "conversations/" + id + "/approvals/" + url.PathEscape(a.ID)
		return s.output.Encode(object{"method": "item/commandExecution/requestApproval", "params": params, "id": a.ID})
	case session.EventApprovalResolved:
		if ev.Approval != nil {
			delete(s.approvals, ev.Approval.ID)
			return s.notify("serverRequest/resolved", object{"threadId": id, "requestId": ev.Approval.ID})
		}
	}
	return nil
}
