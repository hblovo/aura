package file

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
