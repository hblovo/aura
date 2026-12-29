package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/session"
)

// TestAuraCommand 在隔离的进程中执行与发布二进制相同的命令行入口。
func TestAuraCommand(t *testing.T) {
	if os.Getenv("AURA_TEST_CLI") != "1" {
		t.Skip("CLI subprocess")
	}
	i := slices.Index(os.Args, "--")
	if i < 0 {
		t.Fatal("missing CLI arguments")
	}
	os.Args = append([]string{"aura"}, os.Args[i+1:]...)
	main()
}

func TestServePluginReload(t *testing.T) {
	workspaceDir, configDir, source := t.TempDir(), t.TempDir(), t.TempDir()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	command := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, binary, append([]string{"-test.run=^TestAuraCommand$", "--"}, args...)...)
		cmd.Dir = workspaceDir
		cmd.Env = append(os.Environ(), "AURA_TEST_CLI=1", "AURA_API_KEY=", "AURA_CONFIG_DIR="+configDir, "HOME="+workspaceDir, "XDG_CONFIG_HOME="+configDir)
		return cmd
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	host := command("serve", "--addr", addr, "--token", "fixture")
	var output bytes.Buffer
	host.Stdout = &output
	host.Stderr = &output
	if err := host.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		host.Process.Signal(os.Interrupt)
		err := host.Wait()
		if err != nil {
			t.Errorf("serve: %v, %s", err, output.String())
		}
	}()
	request := func(path string, body any) ([]byte, error) {
		var data []byte
		method := "GET"
		if body != nil {
			method = "POST"
			data, err = json.Marshal(body)
			if err != nil {
				return nil, err
			}
		}
		r, err := http.NewRequestWithContext(ctx, method, "http://"+addr+"/api/v1/"+path, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Authorization", "Bearer fixture")
		r.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		result, err := io.ReadAll(resp.Body)
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("%s: %s", resp.Status, result)
		}
		return result, err
	}
	for {
		if _, err := request("health", nil); err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(20 * time.Millisecond)
	}
	data, err := request("conversations", map[string]string{"title": "reload"})
	if err != nil {
		t.Fatal(err)
	}
	var conv struct{ ID string }
	if err := json.Unmarshal(data, &conv); err != nil || conv.ID == "" {
		t.Fatalf("create: %s", data)
	}
	path := "conversations/" + conv.ID
	for i, tc := range []struct{ name, prompt, body string }{
		{"before install", "first", ""},
		{"installed", "/docs:check", "FIRST_SKILL"},
		{"edited", "/docs:check", "UPDATED_SKILL"},
		{"disabled via cli", "/docs:check", ""},
		{"re-enabled via cli", "/docs:check", "UPDATED_SKILL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if i == 3 {
				if out, err := command("plugin", "disable", "docs").CombinedOutput(); err != nil {
					t.Fatalf("disable: %s %v", out, err)
				}
				if out, err := command("plugin", "list").CombinedOutput(); err != nil || !strings.Contains(string(out), "docs\tdisabled") {
					t.Fatalf("list after disable: %s %v", out, err)
				}
			} else if i == 4 {
				if out, err := command("plugin", "enable", "docs").CombinedOutput(); err != nil {
					t.Fatalf("enable: %s %v", out, err)
				}
			} else if tc.body != "" {
				dir := source
				if i == 2 {
					dir = filepath.Join(configDir, "plugins", "docs")
				}
				skill := filepath.Join(dir, "skills", "check", "SKILL.md")
				if err := os.MkdirAll(filepath.Dir(skill), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(skill, []byte("---\nname: check\ndescription: Check text\n---\n"+tc.body), 0600); err != nil {
					t.Fatal(err)
				}
				if i == 1 {
					dir := filepath.Join(source, ".aura-plugin")
					if err := os.MkdirAll(dir, 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte("name: docs\n"), 0600); err != nil {
						t.Fatal(err)
					}
					if out, err := command("plugin", "install", source).CombinedOutput(); err != nil {
						t.Fatalf("install: %s %v", out, err)
					}
				}
			}
			if _, err := request(path+"/messages", map[string]string{"text": tc.prompt}); err != nil {
				t.Fatal(err)
			}
			for {
				data, err := request(path, nil)
				if err != nil {
					t.Fatal(err)
				}
				var snap session.Snapshot
				if err := json.Unmarshal(data, &snap); err != nil {
					t.Fatal(err)
				}
				if len(snap.Turns) == i+1 && snap.Status == session.StatusIdle {
					turn := snap.Turns[i]
					if turn.Status != defs.TurnStatusCompleted {
						t.Fatalf("turn: %+v", turn)
					}
					for _, item := range snap.Items {
						if item.TurnID == turn.TurnID && item.Message != nil && item.Message.Role == defs.RoleUser {
							if item.Message.Text != tc.prompt {
								t.Fatalf("unexpected prompt %+v", item.Message)
							}
							if tc.body == "" && strings.Contains(item.Message.InputContext, "UPDATED_SKILL") {
								t.Fatalf("disabled plugin skill should not be injected: %+v", item.Message)
							}
							if tc.body != "" && !strings.Contains(item.Message.InputContext, tc.body) {
								t.Fatalf("unexpected input %+v", item.Message)
							}
							return
						}
					}
					t.Fatal("user input missing")
				}
				time.Sleep(15 * time.Millisecond)
			}
		})
		if t.Failed() {
			break
		}
	}

	// 跨进程重启持久化验证：停用插件后重启 aura serve，状态与生效结果必须保持一致。
	t.Run("persists disabled plugin across serve restart", func(t *testing.T) {
		if out, err := command("plugin", "disable", "docs").CombinedOutput(); err != nil {
			t.Fatalf("disable before restart: %s %v", out, err)
		}
		// 停止首个 serve 进程并等待退出。
		_ = host.Process.Signal(os.Interrupt)
		if err := host.Wait(); err != nil {
			t.Fatalf("first serve wait: %v, %s", err, output.String())
		}

		// 在同一配置与工作区目录重启全新 serve 进程。
		output.Reset()
		host = command("serve", "--addr", addr, "--token", "fixture")
		host.Stdout = &output
		host.Stderr = &output
		if err := host.Start(); err != nil {
			t.Fatalf("restart serve: %v", err)
		}

		for {
			if _, err := request("health", nil); err == nil {
				break
			}
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			time.Sleep(20 * time.Millisecond)
		}

		extBody, err := request("extensions", nil)
		if err != nil {
			t.Fatalf("GET /extensions after restart: %v", err)
		}
		if !strings.Contains(string(extBody), `"id":"docs"`) || !strings.Contains(string(extBody), `"enabled":false`) {
			t.Fatalf("expected docs to remain disabled after restart: %s", extBody)
		}
		if _, err := request(path+"/messages", map[string]string{"text": "/docs:check"}); err != nil {
			t.Fatalf("submit after restart: %v", err)
		}
		for {
			data, err := request(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			var snap session.Snapshot
			if err := json.Unmarshal(data, &snap); err != nil {
				t.Fatal(err)
			}
			if len(snap.Turns) == 6 && snap.Status == session.StatusIdle {
				lastTurn := snap.Turns[len(snap.Turns)-1]
				for _, item := range snap.Items {
					if item.TurnID == lastTurn.TurnID && item.Message != nil && item.Message.Role == defs.RoleUser {
						if strings.Contains(item.Message.InputContext, "UPDATED_SKILL") {
							t.Fatalf("disabled plugin skill leaked after server restart: %+v", item.Message)
						}
						return
					}
				}
				t.Fatal("user input missing after restart")
			}
			time.Sleep(15 * time.Millisecond)
		}
	})
}

func TestServeOccupiedAddress(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"token", "no-local-auth"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			args := []string{"-test.run=^TestAuraCommand$", "--", "serve", "--addr", listener.Addr().String()}
			if mode == "token" {
				args = append(args, "--token", "fixture")
			} else {
				args = append(args, "--no-local-auth")
			}
			cmd := exec.CommandContext(ctx, binary, args...)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "AURA_TEST_CLI=1", "AURA_API_KEY=", "AURA_HIDE_LOGIN=0", "AURA_CONFIG_DIR="+cmd.Dir, "HOME="+cmd.Dir, "XDG_CONFIG_HOME="+cmd.Dir)
			out, err := cmd.CombinedOutput()
			if err == nil || ctx.Err() != nil || !bytes.Contains(out, []byte(listener.Addr().String())) || bytes.Contains(out, []byte("Runtime listening")) || bytes.Contains(out, []byte("Open PWA")) || bytes.Contains(out, []byte("fixture")) {
				t.Fatalf("expected a bind error without a stale URL: %v %s", err, out)
			}
		})
	}
}
