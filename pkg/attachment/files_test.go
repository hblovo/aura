package attachment

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hblovo/aura/pkg/defs"
)

func TestAttachmentBoundsAndSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   []Upload
		wantErr bool
	}{
		{"same names", []Upload{{"报告.txt", []byte("one")}, {"报告.txt", []byte("two")}}, false},
		{"empty file", []Upload{{"empty", nil}}, false},
		{"outside", []Upload{{"../outside", nil}}, true},
		{"size", []Upload{{"big", make([]byte, MaxFileBytes+1)}}, true},
		{"total", []Upload{{"one", make([]byte, MaxFileBytes)}, {"two", make([]byte, MaxFileBytes)}, {"three", []byte("1")}}, true},
		{"count", make([]Upload, 5), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			refs, err := Save(dir, "conv", tc.files)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Save = %v", err)
			}
			for i, a := range refs {
				data, err := Read(dir, "conv", a)
				if err != nil || string(data) != string(tc.files[i].Data) {
					t.Fatalf("read = %q, %v", data, err)
				}
				if err := os.WriteFile(filepath.Join(dir, a.Path("conv")), []byte("changed"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := Read(dir, "conv", a); err == nil {
					t.Fatal("served modified bytes")
				}
			}
		})
	}
}

func TestCollectRefusesLinks(t *testing.T) {
	for _, linkDirectory := range []bool{true, false} {
		t.Run(map[bool]string{true: "directory", false: "file"}[linkDirectory], func(t *testing.T) {
			dir := t.TempDir()
			external := t.TempDir()
			turn := defs.TurnID("turn")
			export := filepath.Join(dir, ExportDirectory("conv", turn))
			link := export
			target := external
			if !linkDirectory {
				link = filepath.Join(export, "file")
				target = filepath.Join(external, "data")
				if err := os.WriteFile(target, []byte("private"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if _, err := Collect(dir, "conv", turn); err == nil {
				t.Fatal("collected a link")
			}
		})
	}
}
