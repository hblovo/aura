package file

import (
	"context"
	"encoding/json"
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
