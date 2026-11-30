package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hblovo/aura/pkg/workspace"
)

var errReviewStale = errors.New("workspace changed since review; please refresh diff")

type gitFileChange struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

type gitReviewSnapshot struct {
	Status     string          `json:"status"`
	Files      []gitFileChange `json:"files"`
	Diff       string          `json:"diff"`
	Truncated  bool            `json:"truncated"`
	ReviewHash string          `json:"review_hash"`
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
	for _, f := range files {
		if f.Status == "??" {
			content, _, readErr := ws.ReadFile(ctx, f.Path, 16*1024)
			if readErr == nil {
				_, _ = hasher.Write([]byte("\x00untracked:" + f.Path + "\x00" + content))
				diffParts = append(diffParts, fmt.Sprintf("--- /dev/null\n+++ b/%s\n@@ -0,0 +1 @@\n+%s", f.Path, strings.ReplaceAll(content, "\n", "\n+")))
			}
		}
	}

	return gitReviewSnapshot{
		Status:     strings.TrimSpace(statusRes.Output),
		Files:      files,
		Diff:       strings.Join(diffParts, "\n"),
		Truncated:  statusRes.Truncated || stagedRes.Truncated || unstagedRes.Truncated,
		ReviewHash: hex.EncodeToString(hasher.Sum(nil)),
	}, nil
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
