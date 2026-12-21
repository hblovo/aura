package extension

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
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

func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPluginEnableDisableLifecycle(t *testing.T) {
	cfg := t.TempDir()
	ws := t.TempDir()
	home := t.TempDir()

	// 用户独立配置的同名 MCP 服务 shared 优先于插件。
	writeTestFile(t, filepath.Join(cfg, "mcp_servers", "shared.yaml"), "id: shared\ntype: http\nurl: https://standalone.example/mcp\n")
	writeTestFile(t, filepath.Join(cfg, "plugins", "docs", ".aura-plugin", "plugin.yaml"), ""+
		"name: docs\nversion: '2.0'\ndescription: 文档助手\n"+
		"hooks:\n  PreToolUse:\n    - matcher: read_file\n      hooks: [{type: command, command: 'echo ok'}]\n"+
		"mcp_servers:\n  - id: shared\n    type: http\n    url: https://plugin.example/shared\n  - id: docs-mcp\n    type: http\n    url: https://plugin.example/docs\n")
	writeTestFile(t, filepath.Join(cfg, "plugins", "docs", "skills", "check", "SKILL.md"), "---\nname: check\ndescription: 检查文档\n---\nBODY")

	// 1. 初始安装清单与能力统计（含被覆盖的同名 MCP）。
	installed, v1, err := ListInstalledPlugins(cfg)
	if err != nil {
		t.Fatalf("ListInstalledPlugins: %v", err)
	}
	if len(installed) != 1 || installed[0].ID != "docs" || !installed[0].Enabled || installed[0].Status != "enabled" {
		t.Fatalf("unexpected installed plugins: %+v", installed)
	}
	if !slices.Equal(installed[0].Skills, []string{"docs:check"}) || len(installed[0].Hooks) != 1 ||
		!slices.Equal(installed[0].Servers, []string{"shared", "docs-mcp"}) ||
		!slices.Equal(installed[0].OverriddenServers, []string{"shared"}) {
		t.Fatalf("unexpected plugin capabilities: %+v", installed[0])
	}

	// 2. 并发切换同一版本：串行化后仅一次成功，另一次返回版本冲突。
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = SetPluginEnabled(cfg, "docs", false, v1)
		}(i)
	}
	wg.Wait()
	successes, conflicts := 0, 0
	for _, e := range errs {
		if e == nil {
			successes++
		} else if errors.Is(e, ErrVersionConflict) {
			conflicts++
		} else {
			t.Fatalf("unexpected concurrent error: %v", e)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent toggle results: successes=%d conflicts=%d errs=%v", successes, conflicts, errs)
	}

	// 3. 停用后目录不再加载插件能力，但安装目录文件保留，独立同名 MCP 仍有效。
	cat, err := LoadCatalog(cfg, ws, home)
	if err != nil {
		t.Fatalf("LoadCatalog after disable: %v", err)
	}
	if _, ok := cat.Skills["docs:check"]; ok {
		t.Fatal("disabled plugin skill should not be loaded")
	}
	if len(cat.Hooks["PreToolUse"]) != 0 {
		t.Fatal("disabled plugin hooks should not be loaded")
	}
	if len(cat.Servers) != 1 || cat.Servers[0].ID != "shared" || cat.Servers[0].Plugin != "" {
		t.Fatalf("standalone MCP server should remain active: %+v", cat.Servers)
	}
	if _, err := os.Stat(filepath.Join(cfg, "plugins", "docs", ".aura-plugin", "plugin.yaml")); err != nil {
		t.Fatalf("plugin files must remain on disk: %v", err)
	}

	// 4. 重复设置为同一状态返回成功（幂等）。
	resSame, err := SetPluginEnabled(cfg, "docs", false, cat.Version)
	if err != nil || resSame.Enabled {
		t.Fatalf("idempotent disable failed: %+v %v", resSame, err)
	}

	// 5. 过期版本返回 ErrVersionConflict。
	if _, err := SetPluginEnabled(cfg, "docs", true, v1); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale version err = %v, want ErrVersionConflict", err)
	}

	// 6. 重新启用恢复能力，并持久化在磁盘。
	resEnable, err := SetPluginEnabled(cfg, "docs", true, resSame.Version)
	if err != nil || !resEnable.Enabled {
		t.Fatalf("re-enable failed: %+v %v", resEnable, err)
	}
	cat, err = LoadCatalog(cfg, ws, home)
	if err != nil {
		t.Fatalf("LoadCatalog after re-enable: %v", err)
	}
	if _, ok := cat.Skills["docs:check"]; !ok || len(cat.Servers) != 2 {
		t.Fatalf("re-enabled plugin missing capabilities: skills=%v servers=%v", cat.Skills, cat.Servers)
	}

	// 7. 失效插件自救：损坏清单时 LoadCatalog 失败，但 ListInstalledPlugins 可定位并允许停用；重新启用返回 ErrInvalidCatalog 且保留原配置。
	writeTestFile(t, filepath.Join(cfg, "plugins", "broken", ".aura-plugin", "plugin.yaml"), "name: [invalid")
	if _, err := LoadCatalog(cfg, ws, home); err == nil {
		t.Fatal("expected LoadCatalog to fail when broken plugin is enabled")
	}
	installed, brokenVer, err := ListInstalledPlugins(cfg)
	if err != nil {
		t.Fatalf("ListInstalledPlugins with broken plugin: %v", err)
	}
	foundBroken := false
	for _, p := range installed {
		if p.ID == "broken" {
			foundBroken = true
			if p.Status != "error" || p.Error == "" || !p.Enabled {
				t.Fatalf("unexpected broken plugin entry: %+v", p)
			}
		}
	}
	if !foundBroken {
		t.Fatalf("broken plugin missing from installed list: %+v", installed)
	}
	disabledBroken, err := SetPluginEnabled(cfg, "broken", false, brokenVer)
	if err != nil {
		t.Fatalf("disable broken plugin: %v", err)
	}
	if _, err := LoadCatalog(cfg, ws, home); err != nil {
		t.Fatalf("LoadCatalog should recover after disabling broken plugin: %v", err)
	}
	beforeBytes, err := os.ReadFile(filepath.Join(cfg, pluginStateFileName))
	if err != nil {
		t.Fatalf("read plugins.json: %v", err)
	}
	if _, err := SetPluginEnabled(cfg, "broken", true, disabledBroken.Version); !errors.Is(err, ErrInvalidCatalog) {
		t.Fatalf("re-enable broken plugin err = %v, want ErrInvalidCatalog", err)
	}
	afterBytes, err := os.ReadFile(filepath.Join(cfg, pluginStateFileName))
	if err != nil || string(beforeBytes) != string(afterBytes) {
		t.Fatalf("failed validation must preserve original plugins.json: before=%q after=%q err=%v", beforeBytes, afterBytes, err)
	}
}

func TestPluginToggleWriteFailureAndConcurrentSnapshotConsistency(t *testing.T) {
	t.Run("write failure preserves disk and catalog state", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}
		cfg := t.TempDir()
		ws := t.TempDir()
		home := t.TempDir()
		writeTestFile(t, filepath.Join(cfg, "plugins", "docs", ".aura-plugin", "plugin.yaml"), "name: docs\nversion: '1'\n")
		writeTestFile(t, filepath.Join(cfg, "plugins", "docs", "skills", "check", "SKILL.md"), "---\nname: check\ndescription: Check\n---\nBODY")

		// 先正常停用一次，确保 plugins.json 与 .plugins.lock 均已落盘。
		_, v1, err := ListInstalledPlugins(cfg)
		if err != nil {
			t.Fatal(err)
		}
		res, err := SetPluginEnabled(cfg, "docs", false, v1)
		if err != nil {
			t.Fatal(err)
		}
		beforeBytes, err := os.ReadFile(filepath.Join(cfg, pluginStateFileName))
		if err != nil {
			t.Fatal(err)
		}

		// 将配置目录设为只读，使原子写入临时文件失败。
		if err := os.Chmod(cfg, 0500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(cfg, 0700)

		if _, err := SetPluginEnabled(cfg, "docs", true, res.Version); err == nil {
			t.Fatal("expected SetPluginEnabled to fail on read-only config dir")
		}
		afterBytes, err := os.ReadFile(filepath.Join(cfg, pluginStateFileName))
		if err != nil || string(beforeBytes) != string(afterBytes) {
			t.Fatalf("write failure corrupted plugins.json: before=%q after=%q err=%v", beforeBytes, afterBytes, err)
		}
		cat, err := LoadCatalog(cfg, ws, home)
		if err != nil {
			t.Fatalf("LoadCatalog after failed write: %v", err)
		}
		if _, exists := cat.Skills["docs:check"]; exists {
			t.Fatal("failed re-enable must not activate plugin skill")
		}
	})

	t.Run("concurrent snapshot reads never observe torn plugin state", func(t *testing.T) {
		cfg := t.TempDir()
		ws := t.TempDir()
		home := t.TempDir()
		writeTestFile(t, filepath.Join(cfg, "plugins", "docs", ".aura-plugin", "plugin.yaml"), "name: docs\nversion: '1'\n")
		writeTestFile(t, filepath.Join(cfg, "plugins", "docs", "skills", "check", "SKILL.md"), "---\nname: check\ndescription: Check\n---\nBODY")

		stop := make(chan struct{})
		errCh := make(chan error, 8)
		var wg sync.WaitGroup

		// 多个并发读者持续读取 LoadCatalogSnapshot，断言每次快照内部完全自洽。
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					snap, err := LoadCatalogSnapshot(cfg, ws, home)
					if err != nil {
						errCh <- err
						return
					}
					if snap.Err != nil || snap.Catalog == nil || len(snap.Plugins) != 1 {
						errCh <- errors.New("unexpected invalid snapshot during valid toggles")
						return
					}
					enabled := snap.Plugins[0].Enabled
					_, hasSkill := snap.Catalog.Skills["docs:check"]
					if enabled != hasSkill {
						errCh <- errors.New("torn snapshot: plugin enabled flag disagrees with catalog skills")
						return
					}
					if snap.Version != snap.Catalog.Version {
						errCh <- errors.New("torn snapshot: version mismatch")
						return
					}
					time.Sleep(time.Millisecond)
				}
			}()
		}

		// 写者反复切换启停状态。
		for i := range 20 {
			_, ver, err := ListInstalledPlugins(cfg)
			if err != nil {
				close(stop)
				wg.Wait()
				t.Fatal(err)
			}
			if _, err := SetPluginEnabled(cfg, "docs", i%2 == 0, ver); err != nil {
				close(stop)
				wg.Wait()
				t.Fatal(err)
			}
		}
		close(stop)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Aura Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Aura Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPluginProvenanceSubpathUpdateRollbackAndUninstall(t *testing.T) {
	cfg := t.TempDir()
	repo := t.TempDir()

	// 创建本地 Git 仓库，插件放在 plugins/tools 子目录，并在 v1 分支上提交。
	runGit(t, repo, "init", "-b", "main")
	pluginDir := filepath.Join(repo, "plugins", "tools")
	writeTestFile(t, filepath.Join(pluginDir, ".aura-plugin", "plugin.yaml"), "name: tools\nversion: \"1.0.0\"\nskills: skills\n")
	writeTestFile(t, filepath.Join(pluginDir, "skills", "check", "SKILL.md"), "---\nname: check\ndescription: v1 check\n---\nV1_BODY\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "v1")
	commitV1 := runGit(t, repo, "rev-parse", "HEAD")

	// 1. 非法子路径必须被拒绝。
	if _, err := InstallPluginWithOptions(t.Context(), cfg, InstallPluginOpt{
		Source:  "file://" + repo,
		Ref:     "main",
		Subpath: "../escape",
	}); err == nil {
		t.Fatal("expected subpath traversal error")
	}

	// 2. 通过 ref + subpath 安装并记录完整来源元数据。
	name, err := InstallPluginWithOptions(t.Context(), cfg, InstallPluginOpt{
		Source:  "file://" + repo,
		Ref:     "main",
		Subpath: "plugins/tools",
	})
	if err != nil || name != "tools" {
		t.Fatalf("InstallPluginWithOptions = (%q, %v), want tools", name, err)
	}

	installed, ver1, err := ListInstalledPlugins(cfg)
	if err != nil || len(installed) != 1 {
		t.Fatalf("ListInstalledPlugins = (%+v, %v)", installed, err)
	}
	src := installed[0].Source
	if src == nil || src.Type != "git" || src.Ref != "main" || src.Subpath != "plugins/tools" || src.Commit != commitV1 {
		t.Fatalf("unexpected plugin source: %+v", src)
	}

	// 3. 在仓库提交 v2（正常版本），更新应成功并更新版本与提交指纹，且保留插件停用状态。
	if _, err := SetPluginEnabled(cfg, "tools", false, ver1); err != nil {
		t.Fatal(err)
	}
	_, verDisabled, _ := ListInstalledPlugins(cfg)

	writeTestFile(t, filepath.Join(pluginDir, ".aura-plugin", "plugin.yaml"), "name: tools\nversion: \"2.0.0\"\nskills: skills\n")
	writeTestFile(t, filepath.Join(pluginDir, "skills", "check", "SKILL.md"), "---\nname: check\ndescription: v2 check\n---\nV2_BODY\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "v2")
	commitV2 := runGit(t, repo, "rev-parse", "HEAD")

	upd, err := UpdatePlugin(t.Context(), cfg, "tools", verDisabled)
	if err != nil {
		t.Fatalf("UpdatePlugin v2: %v", err)
	}
	if !upd.Updated || upd.PreviousVersion != "1.0.0" || upd.Version != "2.0.0" || upd.PreviousCommit != commitV1 || upd.Commit != commitV2 {
		t.Fatalf("unexpected update result: %+v", upd)
	}
	afterV2, _, _ := ListInstalledPlugins(cfg)
	if afterV2[0].Enabled || afterV2[0].Version != "2.0.0" || afterV2[0].Source.Commit != commitV2 {
		t.Fatalf("expected disabled state and v2 metadata preserved: %+v", afterV2[0])
	}

	// 重新启用后提交一个破坏性的 v3（无效 MCP 传输类型），更新必须失败并完整回滚到 v2。
	if _, err := SetPluginEnabled(cfg, "tools", true, upd.CatalogVersion); err != nil {
		t.Fatal(err)
	}
	_, verEnabled, _ := ListInstalledPlugins(cfg)
	writeTestFile(t, filepath.Join(pluginDir, ".aura-plugin", "plugin.yaml"), "name: tools\nversion: \"3.0.0\"\nmcp_servers: [{id: bad, type: tcp}]\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "v3 broken")

	if _, err := UpdatePlugin(t.Context(), cfg, "tools", verEnabled); !errors.Is(err, ErrInvalidCatalog) {
		t.Fatalf("expected ErrInvalidCatalog on broken v3, got %v", err)
	}
	afterRollback, verAfterRollback, _ := ListInstalledPlugins(cfg)
	if afterRollback[0].Version != "2.0.0" || afterRollback[0].Source.Commit != commitV2 || !afterRollback[0].Enabled {
		t.Fatalf("rollback failed: %+v", afterRollback[0])
	}
	body, err := os.ReadFile(filepath.Join(cfg, "plugins", "tools", "skills", "check", "SKILL.md"))
	if err != nil || !strings.Contains(string(body), "V2_BODY") {
		t.Fatalf("v2 file should remain intact after failed update: %q err=%v", string(body), err)
	}

	// 4. 卸载版本冲突返回 ErrVersionConflict；版本一致时清理目录和状态记录。
	if _, err := UninstallPlugin(cfg, "tools", "stale-version"); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale uninstall err = %v, want ErrVersionConflict", err)
	}
	if _, err := UninstallPlugin(cfg, "tools", verAfterRollback); err != nil {
		t.Fatalf("UninstallPlugin: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg, "plugins", "tools")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plugin dir should be removed, stat err = %v", err)
	}
	remaining, _, err := ListInstalledPlugins(cfg)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected 0 plugins after uninstall, got %+v err=%v", remaining, err)
	}
	if _, err := UninstallPlugin(cfg, "tools", ""); !errors.Is(err, ErrPluginNotFound) {
		t.Fatalf("double uninstall err = %v, want ErrPluginNotFound", err)
	}
}

func TestPluginSecurityIdempotentUpdateAndReinstallState(t *testing.T) {
	cfg := t.TempDir()

	// 1. 拒绝以连字符或空白开头的 Git ref（防参数注入）。
	for _, badRef := range []string{"--orphan", "-f", "main branch", "bad\nref"} {
		if _, err := InstallPluginWithOptions(t.Context(), cfg, InstallPluginOpt{
			Source: "https://example.com/repo.git",
			Ref:    badRef,
		}); err == nil {
			t.Fatalf("expected invalid git ref error for %q", badRef)
		}
	}

	// 2. 克隆失败错误不得泄露 URL 中的凭据或查询参数。
	_, cloneErr := InstallPluginWithOptions(t.Context(), cfg, InstallPluginOpt{
		Source: "https://alice:PRIVATE_SECRET@127.0.0.1:1/repo.git?token=PRIVATE_TOKEN",
	})
	if cloneErr == nil {
		t.Fatal("expected clone error against unreachable port")
	}
	if strings.Contains(cloneErr.Error(), "PRIVATE_SECRET") || strings.Contains(cloneErr.Error(), "PRIVATE_TOKEN") {
		t.Fatalf("git clone error leaked credentials: %v", cloneErr)
	}

	// 3. 本机插件安装后对外视图隐藏宿主机绝对路径；无变更更新返回 Updated=false 且目录版本不变。
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, ".aura-plugin", "plugin.yaml"), "name: localp\nversion: \"1.0\"\n")
	writeTestFile(t, filepath.Join(src, "skills", "ping", "SKILL.md"), "---\nname: ping\ndescription: ping\n---\nPING\n")
	if _, err := InstallPlugin(t.Context(), cfg, src); err != nil {
		t.Fatal(err)
	}
	list, ver1, err := ListInstalledPlugins(cfg)
	if err != nil || len(list) != 1 || list[0].Source == nil {
		t.Fatalf("ListInstalledPlugins = (%+v, %v)", list, err)
	}
	if list[0].Source.Type != "local" || list[0].Source.Location != "" {
		t.Fatalf("local plugin view must omit host path: %+v", list[0].Source)
	}
	noopUpd, err := UpdatePlugin(t.Context(), cfg, "localp", ver1)
	if err != nil {
		t.Fatalf("noop UpdatePlugin: %v", err)
	}
	if noopUpd.Updated || noopUpd.CatalogVersion != ver1 {
		t.Fatalf("expected noop update (Updated=false, same version), got %+v (want ver %s)", noopUpd, ver1)
	}

	// 4. 上游清单损坏时 UpdatePlugin 返回 ErrInvalidCatalog（HTTP 422）并保留原文件。
	writeTestFile(t, filepath.Join(src, ".aura-plugin", "plugin.yaml"), "name: [broken")
	if _, err := UpdatePlugin(t.Context(), cfg, "localp", ver1); !errors.Is(err, ErrInvalidCatalog) {
		t.Fatalf("broken manifest update err = %v, want ErrInvalidCatalog", err)
	}
	writeTestFile(t, filepath.Join(src, ".aura-plugin", "plugin.yaml"), "name: localp\nversion: \"1.0\"\n")

	// 5. 停用后目录被外部删除，重新安装时必须清理残留 disabled 标记，默认处于启用态。
	if _, err := SetPluginEnabled(cfg, "localp", false, ver1); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(cfg, "plugins", "localp")); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallPlugin(t.Context(), cfg, src); err != nil {
		t.Fatalf("reinstall after manual removal: %v", err)
	}
	reinstalled, _, err := ListInstalledPlugins(cfg)
	if err != nil || len(reinstalled) != 1 || !reinstalled[0].Enabled {
		t.Fatalf("reinstalled plugin should start enabled, got %+v err=%v", reinstalled, err)
	}
}
