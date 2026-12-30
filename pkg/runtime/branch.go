package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hblovo/aura/pkg/attachment"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/session"
	"github.com/hblovo/aura/pkg/storage"
)

// ForkConversation 在同一快照中选择分支边界；子会话拥有自己的日志与外部引擎线程。
func (r *runtimeImpl) ForkConversation(ctx context.Context, id defs.ConversationID, through defs.TurnID) (ConversationSummary, error) {
	return r.forkConversation(ctx, id, through, false)
}

func (r *runtimeImpl) RewindConversation(ctx context.Context, id defs.ConversationID, before defs.TurnID) (ConversationSummary, error) {
	if before == "" {
		return ConversationSummary{}, errors.New("请选择要回退的轮次")
	}
	return r.forkConversation(ctx, id, before, true)
}

func (r *runtimeImpl) forkConversation(ctx context.Context, id defs.ConversationID, through defs.TurnID, rewind bool) (ConversationSummary, error) {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return ConversationSummary{}, err
	}
	snap, err := rec.session.GetSnapshot(ctx)
	if err != nil {
		return ConversationSummary{}, err
	}
	turns := snap.Turns
	items := snap.Items
	if through == "" {
		if len(turns) > 0 || snap.Status != session.StatusIdle {
			return ConversationSummary{}, errors.New("请选择已结束的轮次")
		}
	} else {
		found := false
		allowed := map[defs.TurnID]bool{}
		for i, t := range turns {
			if t.Status == defs.TurnStatusRunning {
				break
			}
			allowed[t.TurnID] = true
			if t.TurnID == through {
				if rewind {
					if t.Compaction {
						return ConversationSummary{}, errors.New("请选择包含提问的轮次")
					}
					delete(allowed, t.TurnID)
					turns = turns[:i]
				} else {
					turns = turns[:i+1]
				}
				found = true
				break
			}
		}
		if !found {
			return ConversationSummary{}, errors.New("分支起点不存在或仍在运行")
		}
		// 重启修复条目可能晚于后续轮次落盘，仍按所属轮次归入分支。
		prefix := items[:0]
		beforeLaterTurn := true
		for _, item := range items {
			if item.TurnID != "" && !allowed[item.TurnID] {
				beforeLaterTurn = false
				continue
			}
			if item.TurnID != "" || beforeLaterTurn {
				prefix = append(prefix, item)
			}
		}
		items = prefix
	}
	rec.metaMu.Lock()
	meta := rec.meta
	rec.metaMu.Unlock()
	meta.ID = defs.ConversationID(defs.NewID("conv"))
	meta.RootSessionID = defs.SessionID(defs.NewID("sess"))
	meta.NativeThreadID = ""
	meta.DormantThreads = nil
	// 新线程创建后首次交接可能失败，重试时不能沿用源线程的接收记录。
	for i := range turns {
		turns[i].ThreadSynced = false
	}
	meta.Pinned = false
	meta.BranchedFrom = id
	meta.BranchTurn = through
	meta.BranchBeforeTurn = rewind
	meta.CreatedAt = time.Now().UnixMilli()
	if rewind {
		meta.Title += " · 回退"
	} else {
		meta.Title += " · 分支"
	}

	path := storage.StreamPath(meta.ID)
	stream := storage.StreamID(meta.RootSessionID)
	// 元信息最后写入，重启扫描不会恢复只有部分历史的分支。
	var copied []defs.Attachment
	dir := r.opt.Workspace.GetRootDirectory()
	for _, item := range items {
		if item.Message == nil || len(item.Message.Attachments) == 0 {
			continue
		}
		var files []attachment.Upload
		for _, a := range item.Message.Attachments {
			var data []byte
			data, err = attachment.Read(dir, id, a)
			if err != nil {
				break
			}
			files = append(files, attachment.Upload{Name: a.Name, Data: data})
		}
		if err != nil {
			break
		}
		var refs []defs.Attachment
		refs, err = attachment.Save(dir, meta.ID, files)
		if err != nil {
			break
		}
		item.Message.Attachments = refs
		copied = append(copied, refs...)
	}
	if err == nil {
		err = appendBranchRecords(ctx, r.opt.LogStorage, path, stream, items)
	}
	if err == nil {
		err = appendBranchRecords(ctx, r.opt.LogStorage, path, stream+"_turns", turns)
	}
	if err == nil {
		var summary ConversationSummary
		summary, err = r.startConversation(ctx, meta)
		if err == nil {
			return summary, nil
		}
	}
	attachment.Remove(dir, meta.ID, copied)
	cleanupErr := r.opt.LogStorage.DeletePath(context.WithoutCancel(ctx), path)
	return ConversationSummary{}, errors.Join(fmt.Errorf("创建分支失败: %w", err), cleanupErr)
}

func appendBranchRecords[T any](ctx context.Context, store storage.LogStorage, path storage.StreamPath, stream storage.StreamID, records []T) error {
	if len(records) == 0 {
		return nil
	}
	payloads := make([]json.RawMessage, 0, len(records))
	for _, record := range records {
		payload, err := json.Marshal(record)
		if err != nil {
			return err
		}
		payloads = append(payloads, payload)
	}
	_, err := store.Append(ctx, path, stream, payloads...)
	return err
}
