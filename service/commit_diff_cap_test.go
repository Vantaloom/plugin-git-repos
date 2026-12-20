package service_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"vantaloom.dev/plugins/git-repos/service"
	gitv1 "vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1"
)

func TestGetGitWorkingDiffCapsOversizedDiffAsBinary(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	bigFile := filepath.Join(repo, "big.txt")
	if err := os.WriteFile(bigFile, []byte("initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "big.txt")
	runGit("commit", "-m", "init")

	// Write > 2 MiB change so git diff exceeds maxDiffBytes.
	line := strings.Repeat("x", 1023) + "\n"
	bigContent := strings.Repeat(line, 2300) // ~2.3 MiB
	if err := os.WriteFile(bigFile, []byte(bigContent), 0o644); err != nil {
		t.Fatal(err)
	}

	h := service.NewHandler("")
	scanRes, err := h.ScanGitRepos(context.Background(), connect.NewRequest(&gitv1.ScanGitReposRequest{
		Folders: []*gitv1.GitFolderInput{{WorkspaceRootId: "ws-cap", Name: "cap", Path: repo}},
	}))
	if err != nil || len(scanRes.Msg.GetRepos()) == 0 {
		t.Fatalf("ScanGitRepos failed: %+v err=%v", scanRes, err)
	}
	repoID := scanRes.Msg.GetRepos()[0].GetId()

	diffResp, err := h.GetGitWorkingDiff(context.Background(), connect.NewRequest(&gitv1.GetGitWorkingDiffRequest{
		RepoId: repoID,
		Path:   "big.txt",
	}))
	if err != nil {
		t.Fatalf("GetGitWorkingDiff: %v", err)
	}
	if !diffResp.Msg.GetExists() || !diffResp.Msg.GetBinary() || diffResp.Msg.GetDiff() != "" {
		t.Fatalf("expected oversized diff to be capped as Binary=true with empty Diff, got exists=%v binary=%v diffLen=%d",
			diffResp.Msg.GetExists(), diffResp.Msg.GetBinary(), len(diffResp.Msg.GetDiff()))
	}
}
