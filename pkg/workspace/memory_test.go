package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMemoryFiles(t *testing.T) {
	configDir, project := t.TempDir(), t.TempDir()
	m := NewMemoryFiles(configDir, project)
	if err := m.Write("project/notes/x", "project"); err != nil {
		t.Fatal(err)
	}
	if err := m.Write("user/notes/x", "user"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(configDir, "memory", "user", "link")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		memory     MemoryFiles
		want       string
		invalid    bool
	}{
		{"same project", "project/notes/x", NewMemoryFiles(configDir, project), "project", false},
		{"other project", "project/notes/x", NewMemoryFiles(configDir, t.TempDir()), "", true},
		{"shared user", "user/notes/x", NewMemoryFiles(configDir, t.TempDir()), "user", false},
		{"parent escape", "project/../x", m, "", true},
		{"symlink escape", "user/link/x", m, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, _, err := tc.memory.Read(tc.path, 100)
			if tc.invalid != (err != nil) || text != tc.want {
				t.Fatalf("read %q %v", text, err)
			}
			if tc.name == "parent escape" || tc.name == "symlink escape" {
				if err := tc.memory.Write(tc.path, "outside"); err == nil {
					t.Fatal("write escaped memory scope")
				}
			}
		})
	}
}
