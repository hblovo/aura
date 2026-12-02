package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hblovo/aura/pkg/workspace"
)

var errReviewStale = errors.New("workspace changed since review; please refresh diff")

type gitFileChange struct {
	Path      string `json:"path"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Binary    bool   `json:"binary,omitempty"`
}

type gitReviewSnapshot struct {
	WorkspaceRoot string          `json:"workspace_root,omitempty"`
	Status        string          `json:"status"`
	Files         []gitFileChange `json:"files"`
	Diff          string          `json:"diff"`
	Truncated     bool            `json:"truncated"`
	ReviewHash    string          `json:"review_hash"`
}

type gitFileDiffSnapshot struct {
	Path         string `json:"path"`
	AbsolutePath string `json:"absolute_path,omitempty"`
	Status       string `json:"status"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	Binary       bool   `json:"binary,omitempty"`
	IsDir        bool   `json:"is_dir,omitempty"`
	Truncated    bool   `json:"truncated,omitempty"`
	Diff         string `json:"diff"`
}

type gitNumStat struct {
	additions int
	deletions int
	binary    bool
}

func inspectGitReview(ctx context.Context, ws workspace.Workspace) (gitReviewSnapshot, error) {
	statusRes, err := ws.RunCommand(ctx, workspace.CommandRequest{
		Command: "git status --porcelain=v1",
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return gitReviewSnapshot{}, err
	}
	if statusRes.ExitCode != 0 {
		return gitReviewSnapshot{}, fmt.Errorf("git status failed: %s", strings.TrimSpace(statusRes.Output))
	}

	stagedRes, err := ws.RunCommand(ctx, workspace.CommandRequest{
		Command: "git diff --cached",
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return gitReviewSnapshot{}, err
	}
	if stagedRes.ExitCode != 0 {
		return gitReviewSnapshot{}, fmt.Errorf("git diff --cached failed: %s", strings.TrimSpace(stagedRes.Output))
	}

	unstagedRes, err := ws.RunCommand(ctx, workspace.CommandRequest{
		Command: "git diff",
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return gitReviewSnapshot{}, err
	}
	if unstagedRes.ExitCode != 0 {
		return gitReviewSnapshot{}, fmt.Errorf("git diff failed: %s", strings.TrimSpace(unstagedRes.Output))
	}

	stats := collectGitNumStats(ctx, ws)
	files := parsePorcelainFiles(statusRes.Output)
	hasher := sha256.New()
	_, _ = hasher.Write([]byte(statusRes.Output))
	_, _ = hasher.Write([]byte("\x00"))
	_, _ = hasher.Write([]byte(stagedRes.Output))
	_, _ = hasher.Write([]byte("\x00"))
	_, _ = hasher.Write([]byte(unstagedRes.Output))

	var diffParts []string
	if strings.TrimSpace(stagedRes.Output) != "" {
		diffParts = append(diffParts, stagedRes.Output)
	}
	if strings.TrimSpace(unstagedRes.Output) != "" {
		diffParts = append(diffParts, unstagedRes.Output)
	}
	for i := range files {
		f := &files[i]
		if st, ok := stats[f.Path]; ok {
			f.Additions = st.additions
			f.Deletions = st.deletions
			f.Binary = st.binary
		}
		if f.Status == "??" && !strings.HasSuffix(f.Path, "/") {
			content, _, readErr := ws.ReadFile(ctx, f.Path, 16*1024)
			if readErr == nil {
				_, _ = hasher.Write([]byte("\x00untracked:" + f.Path + "\x00" + content))
				if isBinaryContent(content) {
					f.Binary = true
				} else {
					lines := countContentLines(content)
					f.Additions = lines
					diffParts = append(diffParts, buildUntrackedDiff(f.Path, content))
				}
			}
		}
	}

	return gitReviewSnapshot{
		WorkspaceRoot: ws.GetRootDirectory(),
		Status:        strings.TrimSpace(statusRes.Output),
		Files:         files,
		Diff:          strings.Join(diffParts, "\n"),
		Truncated:     statusRes.Truncated || stagedRes.Truncated || unstagedRes.Truncated,
		ReviewHash:    hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

func inspectGitFileDiff(ctx context.Context, ws workspace.Workspace, relPath string) (gitFileDiffSnapshot, error) {
	relPath = strings.TrimSpace(relPath)
	if relPath == "" {
		return gitFileDiffSnapshot{}, errors.New("path is required")
	}

	statusRes, err := ws.RunCommand(ctx, workspace.CommandRequest{
		Command: "git status --porcelain=v1",
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return gitFileDiffSnapshot{}, err
	}
	if statusRes.ExitCode != 0 {
		return gitFileDiffSnapshot{}, fmt.Errorf("git status failed: %s", strings.TrimSpace(statusRes.Output))
	}

	var matched *gitFileChange
	for _, f := range parsePorcelainFiles(statusRes.Output) {
		if f.Path == relPath {
			cp := f
			matched = &cp
			break
		}
	}
	if matched == nil {
		return gitFileDiffSnapshot{}, fmt.Errorf("file %q has no pending workspace changes", relPath)
	}

	out := gitFileDiffSnapshot{
		Path:         matched.Path,
		AbsolutePath: filepath.Join(ws.GetRootDirectory(), filepath.FromSlash(matched.Path)),
		Status:       matched.Status,
	}

	if matched.Status == "??" {
		if strings.HasSuffix(matched.Path, "/") {
			out.IsDir = true
			return out, nil
		}
		content, truncated, readErr := ws.ReadFile(ctx, matched.Path, 64*1024)
		if readErr != nil {
			return gitFileDiffSnapshot{}, readErr
		}
		if isBinaryContent(content) {
			out.Binary = true
			return out, nil
		}
		out.Additions = countContentLines(content)
		out.Truncated = truncated
		out.Diff = buildUntrackedDiff(matched.Path, content)
		return out, nil
	}

	quoted := shellQuote(matched.Path)
	diffRes, err := ws.RunCommand(ctx, workspace.CommandRequest{
		Command: "git diff --no-color -U3 HEAD -- " + quoted,
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return gitFileDiffSnapshot{}, err
	}
	if diffRes.ExitCode != 0 {
		// 尚无初始提交时回退到 cached + unstaged diff。
		stagedRes, sErr := ws.RunCommand(ctx, workspace.CommandRequest{
			Command: "git diff --no-color -U3 --cached -- " + quoted,
			Timeout: 10 * time.Second,
		})
		if sErr != nil {
			return gitFileDiffSnapshot{}, sErr
		}
		unstagedRes, uErr := ws.RunCommand(ctx, workspace.CommandRequest{
			Command: "git diff --no-color -U3 -- " + quoted,
			Timeout: 10 * time.Second,
		})
		if uErr != nil {
			return gitFileDiffSnapshot{}, uErr
		}
		var parts []string
		if strings.TrimSpace(stagedRes.Output) != "" {
			parts = append(parts, stagedRes.Output)
		}
		if strings.TrimSpace(unstagedRes.Output) != "" {
			parts = append(parts, unstagedRes.Output)
		}
		out.Diff = strings.Join(parts, "\n")
		out.Truncated = stagedRes.Truncated || unstagedRes.Truncated
	} else {
		out.Diff = diffRes.Output
		out.Truncated = diffRes.Truncated
	}

	out.Additions, out.Deletions, out.Binary = summarizeUnifiedDiff(out.Diff)
	return out, nil
}

func collectGitNumStats(ctx context.Context, ws workspace.Workspace) map[string]gitNumStat {
	stats := make(map[string]gitNumStat)
	for _, cmd := range []string{"git diff --numstat --cached", "git diff --numstat"} {
		res, err := ws.RunCommand(ctx, workspace.CommandRequest{Command: cmd, Timeout: 10 * time.Second})
		if err != nil || res.ExitCode != 0 {
			continue
		}
		for _, line := range strings.Split(res.Output, "\n") {
			fields := strings.SplitN(line, "\t", 3)
			if len(fields) != 3 {
				continue
			}
			path := strings.TrimSpace(fields[2])
			if idx := strings.Index(path, " => "); idx >= 0 {
				path = normalizeRenamePath(path)
			}
			cur := stats[path]
			if fields[0] == "-" || fields[1] == "-" {
				cur.binary = true
			} else {
				add, _ := strconv.Atoi(fields[0])
				del, _ := strconv.Atoi(fields[1])
				cur.additions += add
				cur.deletions += del
			}
			stats[path] = cur
		}
	}
	return stats
}

func normalizeRenamePath(raw string) string {
	// 处理 git numstat 的 "{a => b}" 或 "old => new" 形式，提取目标路径。
	if l := strings.Index(raw, "{"); l >= 0 {
		if r := strings.Index(raw[l:], "}"); r > 0 {
			inner := raw[l+1 : l+r]
			if arrow := strings.Index(inner, " => "); arrow >= 0 {
				return raw[:l] + inner[arrow+4:] + raw[l+r+1:]
			}
		}
	}
	if arrow := strings.Index(raw, " => "); arrow >= 0 {
		return strings.TrimSpace(raw[arrow+4:])
	}
	return raw
}

func isBinaryContent(content string) bool {
	sample := content
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	return bytes.IndexByte([]byte(sample), 0) >= 0
}

func countContentLines(content string) int {
	if content == "" {
		return 0
	}
	n := strings.Count(content, "\n")
	if !strings.HasSuffix(content, "\n") {
		n++
	}
	return n
}

func buildUntrackedDiff(path, content string) string {
	trimmed := strings.TrimSuffix(content, "\n")
	lines := strings.Split(trimmed, "\n")
	if content == "" {
		lines = nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n", path, path, path)
	if len(lines) > 0 {
		fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(lines))
		for _, l := range lines {
			b.WriteByte('+')
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func summarizeUnifiedDiff(diff string) (additions, deletions int, binary bool) {
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "Binary files ") || strings.HasPrefix(line, "GIT binary patch") {
			binary = true
			continue
		}
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			additions++
		} else if strings.HasPrefix(line, "-") {
			deletions++
		}
	}
	return additions, deletions, binary
}

func commitReviewedFiles(ctx context.Context, ws workspace.Workspace, message, reviewHash string, requestedFiles []string) (string, error) {
	if strings.TrimSpace(message) == "" {
		return "", errors.New("commit message is required")
	}
	if strings.TrimSpace(reviewHash) == "" {
		return "", errors.New("review_hash is required")
	}
	if len(requestedFiles) == 0 {
		return "", errors.New("at least one reviewed file is required")
	}

	current, err := inspectGitReview(ctx, ws)
	if err != nil {
		return "", err
	}
	if current.ReviewHash != reviewHash {
		return "", errReviewStale
	}

	allowed := make(map[string]string, len(current.Files))
	for _, f := range current.Files {
		allowed[f.Path] = f.Status
	}

	var uniqueFiles []string
	var untrackedToAdd []string
	for _, p := range requestedFiles {
		status, ok := allowed[p]
		if !ok {
			return "", fmt.Errorf("file %q is not in the reviewed change set", p)
		}
		if !slices.Contains(uniqueFiles, p) {
			uniqueFiles = append(uniqueFiles, p)
			if status == "??" {
				untrackedToAdd = append(untrackedToAdd, p)
			}
		}
	}

	if len(untrackedToAdd) > 0 {
		addCmd := "git add -- " + joinShellQuoted(untrackedToAdd)
		addRes, err := ws.RunCommand(ctx, workspace.CommandRequest{Command: addCmd, Timeout: 15 * time.Second})
		if err != nil {
			return "", err
		}
		if addRes.ExitCode != 0 {
			return "", errors.New(strings.TrimSpace(addRes.Output))
		}
	}

	commitCmd := "git commit --only -m " + shellQuote(strings.TrimSpace(message)) + " -- " + joinShellQuoted(uniqueFiles)
	res, err := ws.RunCommand(ctx, workspace.CommandRequest{Command: commitCmd, Timeout: 20 * time.Second})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", errors.New(strings.TrimSpace(res.Output))
	}
	return strings.TrimSpace(res.Output), nil
}

func parsePorcelainFiles(raw string) []gitFileChange {
	var files []gitFileChange
	for _, line := range strings.Split(raw, "\n") {
		if len(line) < 4 {
			continue
		}
		status := strings.TrimSpace(line[:2])
		path := strings.TrimSpace(line[3:])
		if idx := strings.Index(path, " -> "); idx >= 0 {
			path = strings.TrimSpace(path[idx+4:])
		}
		if path != "" {
			files = append(files, gitFileChange{Path: path, Status: status})
		}
	}
	return files
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func joinShellQuoted(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = shellQuote(v)
	}
	return strings.Join(quoted, " ")
}
