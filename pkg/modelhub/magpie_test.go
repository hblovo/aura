package modelhub

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newMagpieTestHub(t *testing.T, port int) ModelHub {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	if err := os.Mkdir(filepath.Join(root, "magpie"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "magpie", "settings.json"), []byte(fmt.Sprintf(`{"port":%d}`, port)), 0600); err != nil {
		t.Fatal(err)
	}
	hub, err := NewModelHub(NewModelHubOpt(filepath.Join(root, "hub.json"), stubModel{}, "test"))
	if err != nil {
		t.Fatal(err)
	}
	return hub
}

func runTestMagpie(t *testing.T, opt LocalMagpieOpt) (*LocalMagpie, func()) {
	t.Helper()
	g := NewLocalMagpie(opt)
	ctx, cancel := context.WithCancel(t.Context())
	exited := make(chan struct{})
	go func() { defer close(exited); g.Run(ctx) }()
	stop := func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(7 * time.Second):
			t.Fatal("gateway did not stop")
		}
	}
	t.Cleanup(stop)
	return g, stop
}

func TestMagpieSubscription(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "magpie")
	t.Setenv("AURA_PRIVATE", "secret")
	script := `#!/bin/sh
test -z "$AURA_PRIVATE" || exit 1
case "$*" in
  "accounts add codex") touch started; exec sleep 30 ;;
  "accounts add claude") read consent && test "$consent" = "yes" ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	g := NewLocalMagpie(LocalMagpieOpt{Binary: binary})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- g.AuthorizeSubscription(ctx, "codex", false) }()
	for {
		if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("login exited before cancellation: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	busy := g.AuthorizeSubscription(ctx, "claude", true)
	cancel()
	if err := <-done; err == nil || busy == nil || !strings.Contains(busy.Error(), "正在授权") {
		t.Fatalf("concurrent=%v cancel=%v", busy, err)
	}
	for _, tc := range []struct {
		provider    string
		consent, ok bool
	}{
		{"unrecognized", true, false}, {"claude", false, false}, {"claude", true, true},
	} {
		if err := g.AuthorizeSubscription(t.Context(), tc.provider, tc.consent); (err == nil) != tc.ok {
			t.Fatalf("retry %s consent=%v: %v", tc.provider, tc.consent, err)
		}
	}
}

func TestMagpieSync(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		conflict, empty, removed bool
	}{
		{"new models", false, false, false}, {"unrelated service", true, false, false},
		{"empty catalog", false, true, false}, {"active model removed", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var changed atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/hello" {
					if tc.conflict {
						fmt.Fprint(w, `{"name":"unrelated"}`)
					} else {
						fmt.Fprint(w, `{"name":"magpie","version":"1"}`)
					}
					return
				}
				if r.URL.Path != "/v1/models" || tc.conflict || r.Header.Get("Authorization") != "Bearer magpie-aura" {
					t.Error("wrong catalog request")
					w.WriteHeader(400)
					return
				}
				switch {
				case !changed.Load():
					fmt.Fprint(w, `{"data":[{"id":"a"},{"id":"b"}]}`)
				case tc.empty:
					fmt.Fprint(w, `{"data":[]}`)
				case tc.removed:
					fmt.Fprint(w, `{"data":[{"id":"c"}]}`)
				default:
					fmt.Fprint(w, `{"data":[{"id":"b","context_window":16384},{"id":"c"}]}`)
				}
			}))
			defer srv.Close()
			hub := newMagpieTestHub(t, srv.Listener.Addr().(*net.TCPAddr).Port)
			if _, err := hub.UpsertProvider(ProviderConfig{ID: "magpie", PresetID: "magpie", BaseURL: "https://example.org/v1", APIKey: "private", Models: []string{"remote"}}); err != nil {
				t.Fatal(err)
			}
			g, _ := runTestMagpie(t, LocalMagpieOpt{Hub: hub})
			initial, err := g.Request(t.Context(), MagpieConnect)
			if tc.conflict {
				if err == nil || len(hub.GetSnapshot().Providers) != 1 {
					t.Fatal("unrelated service accepted")
				}
				return
			}
			if err != nil || !initial.Online || initial.Managed || initial.ModelCount != 2 {
				t.Fatalf("%+v %v", initial, err)
			}
			if _, err := g.Request(t.Context(), MagpieStop); err == nil {
				t.Fatal("stopped external gateway")
			}
			sel := ActiveSelection{Mode: ActiveModeProvider, ProviderID: initial.ProviderID, Model: "b"}
			if _, err := hub.SetActive(sel); err != nil {
				t.Fatal(err)
			}
			changed.Store(true)
			status, err := g.Request(t.Context(), MagpieConnect)
			if (err != nil) != tc.removed || status.Empty != tc.empty {
				t.Fatalf("%+v %v", status, err)
			}
			snap := hub.GetSnapshot()
			if snap.Active != sel || len(snap.Providers) != 2 || !snap.Providers[0].HasKey || snap.Providers[0].DefaultModel != "remote" {
				t.Fatal("unrelated or active provider changed")
			}
			expected := []string{"a", "b"}
			if !tc.empty && !tc.removed {
				expected = []string{"b", "c"}
				if snap.Providers[1].InputLimits["b"] != 16384 {
					t.Fatal("context window missing")
				}
			}
			if !slices.Equal(snap.Providers[1].Models, expected) {
				t.Fatalf("models: %v", snap.Providers[1].Models)
			}
		})
	}
}

// 发行包验收使用真实网关和隔离的用户目录，不连接开发机的账号。
func TestBundledMagpie(t *testing.T) {
	binary := os.Getenv("AURA_MAGPIE_BINARY")
	if binary == "" {
		t.Skip("bundle smoke test")
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	hub := newMagpieTestHub(t, port)
	g, stop := runTestMagpie(t, LocalMagpieOpt{Hub: hub, Binary: binary})
	for _, tc := range []struct {
		action  MagpieAction
		running bool
	}{
		{MagpieInspect, false}, {MagpiePrepare, true}, {MagpieConnect, true}, {MagpieStop, false},
		{MagpiePrepare, false}, {MagpieConnect, true}, {MagpiePrepare, true}, {MagpieStop, false},
	} {
		s, err := g.Request(t.Context(), tc.action)
		if err != nil || !s.Bundled || s.Managed != tc.running || s.Online != tc.running || tc.running && s.Version == "" {
			t.Fatalf("action %d: %+v %v", tc.action, s, err)
		}
		t.Logf("managed=%t version=%s models=%d", s.Managed, s.Version, s.ModelCount)
	}
	stop()
	if _, err := hub.UpsertProvider(ProviderConfig{ID: "magpie-local", PresetID: "magpie", BaseURL: fmt.Sprintf("http://127.0.0.1:%d/v1", port), Models: []string{"saved"}}); err != nil {
		t.Fatal(err)
	}
	g, stop = runTestMagpie(t, LocalMagpieOpt{Hub: hub, Binary: binary})
	s, err := g.Request(t.Context(), MagpieInspect)
	if err != nil || !s.Online || !s.Managed {
		t.Fatalf("startup: %+v %v", s, err)
	}
	stop()
	l, err = net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal("gateway port still occupied", err)
	}
	l.Close()
}

func TestMagpieAutomaticSync(t *testing.T) {
	for _, tc := range []struct {
		name          string
		remove, route bool
	}{
		{"updated catalog", false, false}, {"deleted during sync", true, false}, {"model still routed", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/hello" {
					fmt.Fprint(w, `{"name":"magpie"}`)
					return
				}
				switch requests.Add(1) {
				case 1:
					fmt.Fprint(w, `{"data":[{"id":"a"},{"id":"b"}]}`)
					return
				case 2:
					close(started)
					select {
					case <-r.Context().Done():
						return
					case <-release:
					}
				}
				fmt.Fprint(w, `{"data":[{"id":"a"},{"id":"c"}]}`)
			}))
			t.Cleanup(srv.Close)
			hub := newMagpieTestHub(t, srv.Listener.Addr().(*net.TCPAddr).Port)
			g, _ := runTestMagpie(t, LocalMagpieOpt{Hub: hub, RefreshInterval: 50 * time.Millisecond})
			s, err := g.Request(t.Context(), MagpieConnect)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("no automatic sync")
			}
			if tc.remove {
				if err := hub.DeleteProvider(s.ProviderID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.route {
				if _, err := hub.UpsertRoute(RouteGroup{ID: "route", Targets: []RouteTarget{{ProviderID: s.ProviderID, Model: "b"}}}); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			if _, err := g.Request(t.Context(), MagpieInspect); err != nil {
				t.Fatal(err)
			}
			providers := hub.GetSnapshot().Providers
			if tc.remove {
				if len(providers) != 0 {
					t.Fatal("deleted provider was recreated")
				}
				return
			}
			want := []string{"a", "c"}
			if tc.route {
				want = []string{"a", "b"}
			}
			if len(providers) != 1 || !slices.Equal(providers[0].Models, want) {
				t.Fatalf("want %v, got %v", want, providers)
			}
		})
	}
}
