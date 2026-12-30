package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/hblovo/aura/internal/appserver"
)

func runCodexClient(args []string) error {
	address := os.Getenv("AURA_URL")
	if address == "" {
		address = "http://127.0.0.1:8790"
	}
	opt := appserver.AppServerOpt{URL: address}
	if path := os.Getenv("AURA_TOKEN_FILE"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		opt.Token = strings.TrimSpace(string(data))
	}
	if os.Getenv("AURA_TRACE_METHODS") == "1" {
		opt.Trace = os.Stderr

	}
	s, err := appserver.NewAppServer(opt)
	if err != nil {
		return err
	}
	if args[0] == "app-server" {
		for i, arg := range args {
			if arg == "--listen" && i+1 < len(args) && strings.HasPrefix(args[i+1], "unix://") {
				path := strings.TrimPrefix(args[i+1], "unix://")
				if !filepath.IsAbs(path) {
					return errors.New("请提供私有目录内的绝对 socket 路径")
				}
				dir, err := os.Stat(filepath.Dir(path))
				if err != nil {
					return err
				}
				if dir.Mode().Perm()&0077 != 0 {
					return errors.New("socket 目录必须仅当前用户可访问")
				}
				listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
				if err != nil {
					return err
				}
				defer listener.Close()
				if err = listener.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
					return err
				}
				// Codex 的 Unix 传输使用 WebSocket 握手，每个私有端点只服务一次连接。
				done := make(chan error, 1)
				var accepted atomic.Bool
				server := http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !accepted.CompareAndSwap(false, true) {
						http.Error(w, "already connected", 409)
						return
					}
					listener.Close()
					c, err := websocket.Accept(w, r, nil)
					if err != nil {
						done <- err
						return
					}
					conn := websocket.NetConn(r.Context(), c, websocket.MessageText)
					done <- s.Run(r.Context(), conn, conn)
				})}
				err = server.Serve(listener)
				if accepted.Load() {
					return <-done
				}
				return err
			}
			if arg == "--listen" && (i+1 == len(args) || args[i+1] != "stdio://") || strings.HasPrefix(arg, "--listen=") && arg != "--listen=stdio://" {
				return errors.New("请使用 stdio:// 或 --listen unix://绝对路径")
			}
		}
		return s.Run(context.Background(), os.Stdin, os.Stdout)
	}
	if len(args) != 2 || args[1] != "app" {
		return errors.New("usage: aura codex app")
	}
	if runtime.GOOS != "darwin" {
		return errors.New("Codex Desktop 启动器目前仅支持 macOS")
	}
	dir, err := s.GetWorkspace(context.Background())
	if err != nil {
		return fmt.Errorf("请先在目标工作区启动 aura serve 并检查 AURA_URL: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// 已运行的 Desktop 不会重新读取启动环境。保留用户实例，避免误报接入成功。
	paths, err := exec.Command("/usr/bin/mdfind", "kMDItemCFBundleIdentifier == 'com.openai.codex'").Output()
	if err != nil {
		return err
	}
	var app string
	for _, path := range strings.Split(string(paths), "\n") {
		if strings.HasPrefix(path, "/Applications/") && strings.HasSuffix(path, ".app") {
			app = path
			break
		}
	}
	if app == "" {
		return errors.New("未在 /Applications 找到 Codex Desktop")
	}
	running, err := exec.Command("/bin/ps", "-axo", "command=").Output()
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(running), "\n") {
		if strings.HasPrefix(line, app+"/Contents/MacOS/") {
			return errors.New("Codex Desktop 已运行，未更改其连接。请保存工作并完全退出后，在独立终端执行 aura codex app")
		}
	}
	marker, err := os.MkdirTemp("", "aura-desktop-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(marker)
	cmd := exec.Command("/usr/bin/open", "-a", app, "--env", "CODEX_CLI_PATH="+exe, "--env", "AURA_URL="+address, "--env", "AURA_DESKTOP_HANDSHAKE="+marker)
	if file := os.Getenv("AURA_TOKEN_FILE"); file != "" {
		abs, err := filepath.Abs(file)
		if err != nil {
			return err
		}
		cmd.Args = append(cmd.Args, "--env", "AURA_TOKEN_FILE="+abs)
	}
	cmd.Args = append(cmd.Args, "codex://threads/new?"+url.Values{"path": {dir}}.Encode())
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(filepath.Join(marker, "ready")); err == nil {
			fmt.Println("Codex Desktop 已连接 Aura", address)
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return errors.New("未收到 Desktop 初始化确认，请检查应用登录、组织设置和客户端版本。未更改已保存的配置")
}
