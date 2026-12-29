package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hblovo/aura/pkg/modelhub"
)

// TestDevelopmentHarness 在子进程模拟两个独立的协议端点，Git、命令执行和会话驱动均走真实路径。
func TestDevelopmentHarness(t *testing.T) {
	agent := os.Getenv("AURA_DEVELOP_AGENT")
	if agent == "" {
		t.Skip("harness subprocess")
	}
	mode := os.Getenv("AURA_DEVELOP_CASE")
	in := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	turn := 0
	for in.Scan() {
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct {
				Input, Prompt []struct{ Text string }
				Meta          struct {
					ClaudeCode struct {
						Options struct {
							Model           string
							Env             map[string]string
							Tools           []string
							SettingSources  []string
							StrictMcpConfig bool
						}
					}
				} `json:"_meta"`
			}
		}
		if json.Unmarshal(in.Bytes(), &req) != nil {
			os.Exit(11)
		}
		result := func(value any) { encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": value}) }
		switch req.Method {
		case "initialize":
			result(map[string]int{"protocolVersion": 1})
		case "initialized":
		case "model/list":
			result(map[string]any{"data": []string{}})
		case "thread/start":
			if mode == "repair" && (os.Getenv("AURA_CODEX_PROVIDER_KEY") != "magpie-aura" || !strings.Contains(os.Getenv("AURA_ARGS"), `model="vendor/edit:1"`) || !strings.Contains(os.Getenv("AURA_ARGS"), "127.0.0.1:3425/v1") || strings.Contains(os.Getenv("AURA_ARGS"), "review-key")) {
				os.Exit(25)
			}
			if agent != "codex" {
				os.Exit(12)
			}
			result(map[string]any{"thread": map[string]string{"id": "dev"}})
		case "turn/start":
			turn++
			if mode == "replay" {
				os.Exit(23)
			}
			prompt := req.Params.Input[0].Text
			if turn == 1 && !strings.Contains(prompt, "implement answer") {
				os.Exit(13)
			}
			data := "ready"
			if mode == "repair" {
				switch turn {
				case 1:
					data = "incorrect"
				case 2:
					if !strings.Contains(prompt, "test diagnostic") {
						os.Exit(14)
					}
					data = "valid"
				case 3:
					if !strings.Contains(prompt, "handle edge") {
						os.Exit(15)
					}
				}
			}
			if mode == "binary" {
				data = "blob\x00"
			}
			if mode == "oversized" {
				data = strings.Repeat("x", 100<<10)
			}
			if mode != "empty" {
				if os.WriteFile("answer.txt", []byte(data+"\n"), 0600) != nil || os.WriteFile("ignored.tmp", []byte("ignored"), 0600) != nil {
					os.Exit(16)
				}
			}
			result(map[string]any{"turn": map[string]string{"id": fmt.Sprint(turn)}})
			fmt.Printf(`{"method":"turn/completed","params":{"turn":{"id":"%d","status":"completed"}}}`+"\n", turn)
		case "session/new":
			options := req.Params.Meta.ClaudeCode.Options
			if mode == "repair" && (options.Model != "review-model" || options.Env["ANTHROPIC_API_KEY"] != "review-key" || options.Env["ANTHROPIC_BASE_URL"] != "https://review.example" || os.Getenv("AURA_CODEX_PROVIDER_KEY") != "") {
				os.Exit(26)
			}
			if mode == "replay" && (options.Model != "" || options.Env != nil) {
				os.Exit(27)
			}
			files, err := os.ReadDir(".")
			if agent != "claude-agent-acp" || options.Tools == nil || len(options.Tools) > 0 || !options.StrictMcpConfig || strings.Join(options.SettingSources, ",") != "user" || err != nil || len(files) != 0 {
				os.Exit(17)
			}
			if os.WriteFile("marker", nil, 0600) != nil {
				os.Exit(18)
			}
			result(map[string]string{"sessionId": "review"})
		case "session/prompt":
			prompt := req.Params.Prompt[0].Text
			if !strings.Contains(prompt, "implement answer") || !strings.Contains(prompt, "+++ b/answer.txt") || strings.Contains(prompt, "test diagnostic") || strings.Contains(prompt, "handle edge") || strings.Contains(prompt, "ignored.tmp") {
				os.Exit(19)
			}
			msg := `{"verdict":"approve","findings":[]}`
			switch mode {
			case "malformed":
				msg = "looks good"
			case "contradiction":
				msg = `{"verdict":"approve","findings":["broken"]}`
			case "missing":
				msg = `{"verdict":"approve"}`
			case "duplicate":
				msg = `{"verdict":"changes_requested","verdict":"approve","findings":[]}`
			case "extra":
				msg = `{"verdict":"approve","findings":[],"errors":["incomplete"]}`
			case "trailing":
				msg = `{"verdict":"approve","findings":[]} {}`
			case "repeat", "limit":
				msg = `{"verdict":"changes_requested","findings":["handle edge"]}`
			case "repair":
				if strings.Contains(prompt, "+valid\n") {
					msg = `{"verdict":"changes_requested","findings":["handle edge"]}`
				} else if !strings.Contains(prompt, "+ready\n") {
					os.Exit(20)
				}
			}
			update := map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": msg}}
			encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "review", "update": update}})
			if mode == "cancelled" {
				result(map[string]string{"stopReason": "cancelled"})
			} else {
				result(map[string]string{"stopReason": "end_turn"})
			}
		default:
			os.Exit(21)
		}
	}
	os.Exit(0)
}

func TestDevelop(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("AURA_CONFIG_DIR", home)
	repo := t.TempDir()
	bin := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AURA_DEVELOP_EXE", executable)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range []string{"codex", "claude-agent-acp"} {
		script := fmt.Sprintf("#!/bin/sh\nexport AURA_DEVELOP_AGENT=%s AURA_ARGS=\"$*\"\nexec \"$AURA_DEVELOP_EXE\" -test.run=^TestDevelopmentHarness$\n", name)
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		data, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, data)
		}
		return string(data)
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored.tmp\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("-c", "user.name=Aura", "-c", "user.email=aura@example.org", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	if err := os.WriteFile(filepath.Join(repo, "local.txt"), []byte("user draft"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "local.txt")
	before := git("status", "--porcelain")
	for _, tc := range []struct{ name, wantErr string }{
		{"repair", ""}, {"malformed", "invalid review JSON"}, {"contradiction", "invalid or contradictory"}, {"missing", "invalid or contradictory"},
		{"repeat", "without progress"}, {"limit", "repair limit"}, {"empty", "did not produce"}, {"binary", "UTF-8 text"},
		{"duplicate", "invalid review JSON"}, {"extra", "invalid review JSON"}, {"trailing", "invalid review JSON"}, {"cancelled", "context canceled"}, {"oversized", "review limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AURA_DEVELOP_CASE", tc.name)
			var flags []string
			if tc.name == "repair" {
				root := t.TempDir()
				t.Setenv("HOME", root)
				t.Setenv("XDG_CONFIG_HOME", root)
				t.Setenv("AURA_CONFIG_DIR", root)
				hub, err := modelhub.NewModelHub(modelhub.NewModelHubOpt(filepath.Join(root, "model_hub.json"), &interactiveDemoModel{}, ""))
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range []modelhub.ProviderConfig{
					{ID: "local", PresetID: "magpie", Name: "local", BaseURL: "http://127.0.0.1:3425/v1", Models: []string{"vendor/edit:1", "other"}},
					{ID: "review", PresetID: "custom", Name: "review", Protocol: modelhub.ProtocolAnthropic, BaseURL: "https://review.example/v1", APIKey: "review-key", Models: []string{"review-model"}},
				} {
					if _, err := hub.UpsertProvider(p); err != nil {
						t.Fatal(err)
					}
				}
				models := modelhub.DevelopmentModels{Codex: modelhub.RouteTarget{ProviderID: "local", Model: "other"}, Claude: modelhub.RouteTarget{ProviderID: "review", Model: "review-model"}}
				if err := hub.SetDevelopmentModels(models); err != nil {
					t.Fatal(err)
				}
				flags = []string{"--codex", "local:vendor/edit:1"}
				for _, arg := range []string{"bad", "local:missing", "review:review-model"} {
					if err := runDevelop(t.Context(), []string{"--codex", arg, "implement answer"}, &bytes.Buffer{}); err == nil || (!strings.Contains(err.Error(), "Codex") && !strings.Contains(err.Error(), "codex")) {
						t.Fatalf("override %q: %v", arg, err)
					}
				}
			}
			out := filepath.Join(t.TempDir(), "results")
			limit := "2"
			if tc.name == "limit" {
				limit = "0"
			}
			var progress bytes.Buffer
			test := `echo 'test diagnostic'; test ! -f local.txt && test ! -f ignored.tmp && grep -Eq '^(valid|ready)$' answer.txt`
			err := runDevelop(t.Context(), append(flags, "--repo", repo, "--out", out, "--test", test, "--max-fixes", limit, "implement answer"), &progress)
			if git("status", "--porcelain") != before || git("show", ":local.txt") != "user draft" {
				t.Fatal("original checkout or index changed")
			}
			approved := filepath.Join(out, "approved.patch")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want %q got %v\n%s", tc.wantErr, err, progress.String())
				}
				if _, err := os.Stat(approved); !os.IsNotExist(err) {
					t.Fatal("unexpected approved patch")
				}
				return
			}
			if err != nil {
				t.Fatalf("%v\n%s", err, progress.String())
			}
			git("apply", "--check", approved)
			patch, err := os.ReadFile(approved)
			if err != nil || !bytes.Contains(patch, []byte("+ready\n")) {
				t.Fatalf("wrong patch: %s %v", patch, err)
			}
			data, err := os.ReadFile(filepath.Join(out, "report.json"))
			var report developmentReport
			if err != nil || json.Unmarshal(data, &report) != nil || !report.Approved || len(report.Rounds) != 3 {
				t.Fatalf("bad report: %s %v", data, err)
			}
			if report.Models.Codex.Model != "vendor/edit:1" || report.Models.Claude.Model != "review-model" || bytes.Contains(data, []byte("review-key")) || strings.Contains(progress.String(), "review-key") {
				t.Fatal("incorrect or unsafe model report")
			}
			a, b, c := report.Rounds[0], report.Rounds[1], report.Rounds[2]
			if a.TestExit == 0 || a.Review != nil ||
				b.TestExit != 0 || b.Review == nil || b.Review.Verdict != "changes_requested" ||
				c.TestExit != 0 || c.Review == nil || c.Review.Verdict != "approve" || c.PatchSHA256 == b.PatchSHA256 {
				t.Fatalf("wrong sequence: %s", data)
			}
			if fmt.Sprintf("%x", sha256.Sum256(patch)) != c.PatchSHA256 {
				t.Fatal("approved patch differs from reviewed content")
			}
			t.Setenv("AURA_DEVELOP_CASE", "replay")
			replay := filepath.Join(t.TempDir(), "results")
			if err := runDevelop(t.Context(), []string{"--claude", "default", "--repo", repo, "--out", replay, "--test", test, "--patch", approved, "implement answer"}, &progress); err != nil {
				t.Fatalf("replay: %v\n%s", err, progress.String())
			}
			got, err := os.ReadFile(filepath.Join(replay, "approved.patch"))
			if err != nil || !bytes.Equal(got, patch) {
				t.Fatalf("replay changed candidate: %v", err)
			}
		})
	}
}
