package extension

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInstallPlugin(t *testing.T) {
	for _, tc := range []struct {
		name, manifest, body string
		valid                bool
	}{
		{"native", ".aura-plugin/plugin.yaml", "name: docs\n", true},
		{"codex", ".codex-plugin/plugin.json", `{"name":"docs","skills":["extras"]}`, true},
		{"unsupported transport", ".aura-plugin/plugin.yaml", "name: docs\nmcp_servers: [{id: bad, type: tcp}]\n", false},
		{"invalid path", ".aura-plugin/plugin.yaml", "name: docs\nskills: ../outside\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, src := t.TempDir(), t.TempDir()
			path := filepath.Join(src, tc.manifest)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			name, err := InstallPlugin(t.Context(), cfg, src)
			if tc.valid {
				if err != nil || name != "docs" {
					t.Fatalf("install %q: %v", name, err)
				}
				if _, err := InstallPlugin(t.Context(), cfg, src); err == nil {
					t.Fatal("duplicate install succeeded")
				}
			} else {
				if err == nil {
					t.Fatal("invalid plugin installed")
				}
				files, err := os.ReadDir(filepath.Join(cfg, "plugins"))
				if err != nil || len(files) != 0 {
					t.Fatalf("partial installation: %v %v", files, err)
				}
			}
		})
	}
}
