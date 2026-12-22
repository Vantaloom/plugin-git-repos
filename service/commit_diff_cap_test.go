package service_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"vantaloom.dev/plugins/git-repos/service"
	gitv1 "vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1"
)

func TestGetGitWorkingDiffCapsOversizedDiffAsBinary(t *testing.T) {
	repo := t.TempDir()
	gitExec(t, repo, "init")
	bigFile := filepath.Join(repo, "big.txt")
	if err := os.WriteFile(bigFile, []byte("initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitExec(t, repo, "add", "big.txt")
	gitExec(t, repo, "commit", "-m", "init")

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
