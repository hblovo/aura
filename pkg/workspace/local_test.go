package workspace

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestLocalWorkspaceFiles(t *testing.T) {
	root := t.TempDir()
	ws, err := NewLocalWorkspace(NewLocalWorkspaceOpt(root))
	if err != nil {
		t.Fatalf("NewLocalWorkspace: %v", err)
	}

	tests := []struct {
		name    string
		path    string
		content string
		wantErr error
	}{
		{
			name:    "write inside workspace",
			path:    "sub/hello.txt",
			content: "hello aura",
		},
		{
			name:    "reject path traversal outside workspace",
			path:    "../escape.txt",
			content: "bad",
			wantErr: ErrOutsideWorkspace,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ws.WriteFile(context.Background(), tc.path, []byte(tc.content), 0o644)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got err %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			got, truncated, err := ws.ReadFile(context.Background(), tc.path, 1024)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if truncated || got != tc.content {
				t.Fatalf("got (%q, %v), want (%q, false)", got, truncated, tc.content)
			}
		})
	}
}

func TestLocalWorkspaceRunCommand(t *testing.T) {
	ws, err := NewLocalWorkspace(NewLocalWorkspaceOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewLocalWorkspace: %v", err)
	}

	tests := []struct {
		name         string
		cmd          string
		timeout      time.Duration
		wantContains string
		wantCode     int
		wantTimeout  bool
	}{
		{
			name:         "echo succeeds",
			cmd:          "echo aura-ok",
			timeout:      5 * time.Second,
			wantContains: "aura-ok",
			wantCode:     0,
		},
		{
			name:        "command timeout kills process group",
			cmd:         "sleep 5",
			timeout:     150 * time.Millisecond,
			wantCode:    -1,
			wantTimeout: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ws.RunCommand(context.Background(), CommandRequest{
				Command: tc.cmd,
				Timeout: tc.timeout,
			})
			if err != nil {
				t.Fatalf("RunCommand: %v", err)
			}
			if res.TimedOut != tc.wantTimeout {
				t.Fatalf("TimedOut = %v, want %v", res.TimedOut, tc.wantTimeout)
			}
			if tc.wantContains != "" && !strings.Contains(res.Output, tc.wantContains) {
				t.Fatalf("output %q does not contain %q", res.Output, tc.wantContains)
			}
			if !tc.wantTimeout && res.ExitCode != tc.wantCode {
				t.Fatalf("ExitCode = %d, want %d", res.ExitCode, tc.wantCode)
			}
		})
	}
}
