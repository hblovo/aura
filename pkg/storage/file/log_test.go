package file

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/storage"
)

func TestFileLogStorage(t *testing.T) {
	tests := []struct {
		name      string
		payloads  []string
		limit     int
		wantPages [][]storage.Ordinal
	}{
		{
			name:      "append and paginate",
			payloads:  []string{`{"n":1}`, `{"n":2}`, `{"n":3}`},
			limit:     2,
			wantPages: [][]storage.Ordinal{{1, 2}, {3}},
		},
		{
			name:      "read all without limit",
			payloads:  []string{`{"a":"x"}`, `{"a":"y"}`},
			limit:     0,
			wantPages: [][]storage.Ordinal{{1, 2}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewFileLogStorage(NewFileLogStorageOpt(t.TempDir()))
			if err != nil {
				t.Fatalf("NewFileLogStorage: %v", err)
			}

			raw := make([]json.RawMessage, len(tc.payloads))
			for i, p := range tc.payloads {
				raw[i] = json.RawMessage(p)
			}

			infos, err := store.Append(context.Background(), "conv_1", "sess_1", raw...)
			if err != nil {
				t.Fatalf("Append: %v", err)
			}
			if len(infos) != len(tc.payloads) {
				t.Fatalf("got %d infos, want %d", len(infos), len(tc.payloads))
			}

			var cursor storage.Ordinal
			for pageIdx, wantOrdinals := range tc.wantPages {
				page, err := store.List(context.Background(), storage.ListLogEntriesRequest{
					Path:     "conv_1",
					StreamID: "sess_1",
					Cursor:   cursor,
					Limit:    tc.limit,
				})
				if err != nil {
					t.Fatalf("List page %d: %v", pageIdx, err)
				}
				if len(page.Items) != len(wantOrdinals) {
					t.Fatalf("page %d got %d items, want %d", pageIdx, len(page.Items), len(wantOrdinals))
				}
				for i, item := range page.Items {
					if item.Ordinal != wantOrdinals[i] {
						t.Fatalf("page %d item %d got ordinal %d, want %d", pageIdx, i, item.Ordinal, wantOrdinals[i])
					}
				}
				cursor = page.Next
			}
			if cursor != 0 {
				t.Fatalf("expected final cursor 0, got %d", cursor)
			}

			if err := store.DeletePath(context.Background(), "conv_1"); err != nil {
				t.Fatalf("DeletePath: %v", err)
			}
			after, err := store.List(context.Background(), storage.ListLogEntriesRequest{
				Path:     "conv_1",
				StreamID: "sess_1",
			})
			if err != nil {
				t.Fatalf("List after delete: %v", err)
			}
			if len(after.Items) != 0 {
				t.Fatalf("expected empty after delete, got %d", len(after.Items))
			}
		})
	}
}

// TestFileLogStorageValidationAndIntegrity 回归验证 R10：
// 1. 批次内包含非法 JSON 时整体拒绝且不产生半写入；
// 2. 损坏尾行或非严格递增序号在读写时均报错；
// 3. 跨流并发追加与长历史追加保持序号连续与竞态安全。
func TestFileLogStorageValidationAndIntegrity(t *testing.T) {
	t.Run("invalid payload in batch writes nothing", func(t *testing.T) {
		root := t.TempDir()
		store, err := NewFileLogStorage(NewFileLogStorageOpt(root))
		if err != nil {
			t.Fatalf("NewFileLogStorage: %v", err)
		}

		_, err = store.Append(
			context.Background(),
			"conv_bad",
			"sess_1",
			json.RawMessage(`{"ok":true}`),
			json.RawMessage(`{broken-json`),
		)
		if err == nil || !strings.Contains(err.Error(), "not valid json") {
			t.Fatalf("Append err = %v, want invalid json error", err)
		}

		page, err := store.List(context.Background(), storage.ListLogEntriesRequest{
			Path:     "conv_bad",
			StreamID: "sess_1",
		})
		if err != nil {
			t.Fatalf("List after failed batch: %v", err)
		}
		if len(page.Items) != 0 {
			t.Fatalf("expected 0 items persisted after invalid batch, got %d", len(page.Items))
		}
	})

	corruptCases := []struct {
		name        string
		content     string
		wantErrPart string
	}{
		{
			name:        "missing payload",
			content:     `{"ordinal":1}` + "\n",
			wantErrPart: "missing payload",
		},
		{
			name:        "non-monotonic ordinal",
			content:     "{\"ordinal\":1,\"updated_at\":1,\"payload\":{\"a\":1}}\n{\"ordinal\":1,\"updated_at\":2,\"payload\":{\"a\":2}}\n",
			wantErrPart: "non-monotonic ordinal",
		},
		{
			name:        "complete json missing line terminator",
			content:     `{"ordinal":1,"updated_at":1,"payload":{}}`,
			wantErrPart: "unterminated",
		},
		{
			name:        "corrupt tail line",
			content:     "{\"ordinal\":1,\"updated_at\":1,\"payload\":{\"a\":1}}\n{truncated-tail\n",
			wantErrPart: "corrupt log entry",
		},
	}

	for _, tc := range corruptCases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "conv_corrupt")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "sess_1.jsonl"), []byte(tc.content), 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}

			store, err := NewFileLogStorage(NewFileLogStorageOpt(root))
			if err != nil {
				t.Fatalf("NewFileLogStorage: %v", err)
			}
			if _, err := store.List(context.Background(), storage.ListLogEntriesRequest{
				Path:     "conv_corrupt",
				StreamID: "sess_1",
			}); err == nil || !strings.Contains(err.Error(), tc.wantErrPart) {
				t.Fatalf("List err = %v, want substring %q", err, tc.wantErrPart)
			}
			if _, err := store.Append(context.Background(), "conv_corrupt", "sess_1", json.RawMessage(`{"ok":true}`)); err == nil || !strings.Contains(err.Error(), tc.wantErrPart) {
				t.Fatalf("Append err = %v, want substring %q", err, tc.wantErrPart)
			}
		})
	}

	t.Run("concurrent cross-stream appends and restart continuation", func(t *testing.T) {
		root := t.TempDir()
		store, err := NewFileLogStorage(NewFileLogStorageOpt(root))
		if err != nil {
			t.Fatalf("NewFileLogStorage: %v", err)
		}

		const streams = 4
		const perStream = 30
		var wg sync.WaitGroup
		errCh := make(chan error, streams)
		for sIdx := range streams {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				path := storage.StreamPath(fmt.Sprintf("conv_%d", idx))
				for n := range perStream {
					if _, err := store.Append(context.Background(), path, "sess_root", json.RawMessage(fmt.Sprintf(`{"n":%d}`, n))); err != nil {
						errCh <- err
						return
					}
				}
			}(sIdx)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent Append failed: %v", err)
		}

		// 重新打开存储实例验证冷启动尾序号接续。
		reopened, err := NewFileLogStorage(NewFileLogStorageOpt(root))
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		infos, err := reopened.Append(context.Background(), "conv_0", "sess_root", json.RawMessage(`{"n":30}`))
		if err != nil {
			t.Fatalf("reopened Append: %v", err)
		}
		if len(infos) != 1 || infos[0].Ordinal != perStream+1 {
			t.Fatalf("got infos %+v, want ordinal %d", infos, perStream+1)
		}
	})
}

func TestSharedLogPagination(t *testing.T) {
	dir := t.TempDir()
	left, _ := NewFileLogStorage(NewFileLogStorageOpt(dir))
	right, _ := NewFileLogStorage(NewFileLogStorageOpt(dir))
	ctx := t.Context()
	large := json.RawMessage(`"` + strings.Repeat("长行", 2048) + `"`)
	var tasks sync.WaitGroup
	for _, store := range []storage.LogStorage{left, right} {
		tasks.Go(func() {
			for range 8 {
				if _, err := store.Append(ctx, "conv", "items", large); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	tasks.Wait()
	for _, tc := range []struct{ cursor, first, next storage.Ordinal }{
		{0, 1, 2}, {9, 10, 11}, {2, 3, 4}, {14, 15, 0},
	} {
		page, err := left.List(ctx, storage.ListLogEntriesRequest{Path: "conv", StreamID: "items", Cursor: tc.cursor, Limit: 2})
		if err != nil || len(page.Items) != 2 || page.Items[0].Ordinal != tc.first || page.Next != tc.next || string(page.Items[1].Payload) != string(large) {
			t.Fatalf("cursor %d: got %d items, next %d, %v", tc.cursor, len(page.Items), page.Next, err)
		}
	}
	f, err := os.OpenFile(filepath.Join(dir, "conv", "items.jsonl"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	// 超时后释放外部锁，即使等待取消失效，回归也能报告失败并退出。
	unlock := time.AfterFunc(2*time.Second, func() { _ = f.Close() })
	defer unlock.Stop()
	waiting, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := left.Append(waiting, "conv", "items", large)
		done <- err
	}()
	defer func() {
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("blocked append escaped cancellation: %v", err)
		}
	}()
	for _, op := range []string{"read", "append"} {
		t.Run(op, func(t *testing.T) {
			wait, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
			defer cancel()
			var err error
			if op == "read" {
				_, err = left.List(wait, storage.ListLogEntriesRequest{Path: "conv", StreamID: "items"})
			} else {
				_, err = left.Append(wait, "conv", "items", large)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("lock cancellation: %v", err)
			}
		})
	}
}

// BenchmarkLogPagination 按连续游标读取完整日志，计入每页的文件打开、读取和解码。
func BenchmarkLogPagination(b *testing.B) {
	store, err := NewFileLogStorage(NewFileLogStorageOpt(b.TempDir()))
	if err != nil {
		b.Fatal(err)
	}
	entries := make([]json.RawMessage, 8192)
	payload := json.RawMessage(`{"text":"` + strings.Repeat("a", 512) + `"}`)
	for i := range entries {
		entries[i] = payload
	}
	if _, err := store.Append(b.Context(), "conv", "items", entries...); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		req := storage.ListLogEntriesRequest{Path: "conv", StreamID: "items", Limit: 16}
		total := 0
		for {
			page, err := store.List(b.Context(), req)
			if err != nil {
				b.Fatal(err)
			}
			total += len(page.Items)
			if page.Next == 0 {
				break
			}
			req.Cursor = page.Next
		}
		if total != len(entries) {
			b.Fatal(total)
		}
	}
}

func TestLogCursorAndTailIntegrity(t *testing.T) {
	for _, tc := range []struct {
		name        string
		replacement string
		wantOrdinal storage.Ordinal
	}{
		{"replace with shorter log", "{\"ordinal\":9,\"payload\":true}\n", 10},
		{"broken replacement", "truncated", 0},
		{"ordinal overflow", "{\"ordinal\":18446744073709551615,\"payload\":true}\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store, err := NewFileLogStorage(NewFileLogStorageOpt(dir))
			if err != nil {
				t.Fatal(err)
			}
			raw := json.RawMessage("true")
			if _, err := store.Append(t.Context(), "conv", "items", raw, raw, raw); err != nil {
				t.Fatal(err)
			}
			req := storage.ListLogEntriesRequest{Path: "conv", StreamID: "items", Limit: 1}
			page, err := store.List(t.Context(), req)
			if err != nil || page.Next != 1 {
				t.Fatalf("first page: %+v, %v", page, err)
			}
			path := filepath.Join(dir, "conv", "items.jsonl")
			if err := os.WriteFile(path, []byte(tc.replacement), 0600); err != nil {
				t.Fatal(err)
			}
			infos, err := store.Append(t.Context(), "conv", "items", raw)
			if tc.wantOrdinal == 0 {
				data, readErr := os.ReadFile(path)
				if err == nil || readErr != nil || string(data) != tc.replacement {
					t.Fatalf("bad log modified: %q, %v, %v", data, err, readErr)
				}
				return
			}
			if err != nil || infos[0].Ordinal != tc.wantOrdinal {
				t.Fatalf("append: %+v, %v", infos, err)
			}
			req.Cursor = page.Next
			page, err = store.List(t.Context(), req)
			if err != nil || page.Next != 9 || len(page.Items) != 1 || page.Items[0].Ordinal != 9 {
				t.Fatalf("resumed: %+v, %v", page, err)
			}
		})
	}
}
