package service_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"vantaloom.dev/plugins/git-repos/service"
	commonv1 "vantaloom.dev/proto/gen/vantaloom/common/v1"
	gitv1 "vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1"
	"vantaloom.dev/sdk/go/proc"
)

func TestExtreme200kCommitsStreamingParseGCAndFirstPageUnder60ms(t *testing.T) {
	const commitCount = 200_000

	// Stream 200,000 realistic `-z` git log records through an `io.Pipe` (simulating live `git log` stdout pipe)
	// so peak memory never buffers the raw stream!
	pr, pw := io.Pipe()
	go func() {
		var chunk bytes.Buffer
		chunk.Grow(64 * 1024)
		for i := 0; i < commitCount; i++ {
			parent := ""
			if i+1 < commitCount {
				parent = fmt.Sprintf("%040x", i+1)
			}
			dec := ""
			if i == 0 {
				dec = "HEAD -> main, origin/main, tag: v3.0.0"
			}
			fmt.Fprintf(
				&chunk,
				"%040x\x1f%08x\x1f%s\x1fClaude Agent\x1fnoreply@anthropic.com\x1f%d\x1f%s\x1ffeat(v3): milestone commit #%d\x1fBody details line 1\r\nBody line 2\x00",
				i, i&0xFFFFFFFF, parent, 1765000000-int64(i)*60, dec, i,
			)
			if chunk.Len() >= 32*1024 {
				_, _ = pw.Write(chunk.Bytes())
				chunk.Reset()
			}
		}
		if chunk.Len() > 0 {
			_, _ = pw.Write(chunk.Bytes())
		}
		_ = pw.Close()
	}()

	tParse0 := time.Now()
	ca, err := service.StreamParseGitLogToArena(pr, "__synthetic__", commitCount)
	parseElapsed := time.Since(tParse0)
	if err != nil || ca.Len() != commitCount {
		t.Fatalf("StreamParseGitLogToArena failed: len=%d err=%v", ca.Len(), err)
	}

	runtime.GC()
	var ms runtime.MemStats
	tGC0 := time.Now()
	runtime.GC()
	gcWall := time.Since(tGC0)
	runtime.ReadMemStats(&ms)
	pauseUs := float64(ms.PauseNs[(ms.NumGC+255)%256]) / 1000.0
	heapMB := float64(ms.HeapAlloc) / (1024 * 1024)
	t.Logf("Stream-parsed %d commits into pointer-free CommitArena in %v | Heap=%.2f MB (%d objs) | GC STW=%.1f µs (wall=%v)",
		commitCount, parseElapsed, heapMB, ms.HeapObjects, pauseUs, gcWall)

	if pauseUs > 2000 {
		t.Fatalf("GC STW pause exceeded 2ms budget: %.1f µs", pauseUs)
	}

	h := service.NewHandler("")
	h.RegisterSyntheticCommitArena("repo-200k", "vantaloom-mono", `D:\Projects\vantaloom-mono`, ca)

	// Measure First Page (200 commits + exact total_count = 200,000) latency -> Red line < 60ms!
	tPage0 := time.Now()
	page1, err := h.ListGitCommits(context.Background(), connect.NewRequest(&gitv1.ListGitCommitsRequest{
		RepoId: "repo-200k",
		Page:   &commonv1.PageRequest{Limit: 200},
	}))
	page1Elapsed := time.Since(tPage0)
	if err != nil {
		t.Fatalf("ListGitCommits page 1 failed: %v", err)
	}
	t.Logf("200k commits Page 1 (200 items + totalCount=%d) served in %v (budget < 60ms)",
		page1.Msg.PageMeta.TotalCount, page1Elapsed)

	if page1Elapsed > 60*time.Millisecond {
		t.Fatalf("Page 1 exceeded 60ms red line: %v", page1Elapsed)
	}
	if page1.Msg.PageMeta.TotalCount != commitCount || !page1.Msg.PageMeta.HasMore || len(page1.Msg.Commits) != 200 {
		t.Fatalf("unexpected page1 meta: %+v len=%d", page1.Msg.PageMeta, len(page1.Msg.Commits))
	}
	// Verify HEAD commit refs, LF body normalization, and Agent author detection
	headCommit := page1.Msg.Commits[0]
	if headCommit.Author.Kind != gitv1.GitAuthorKind_GIT_AUTHOR_KIND_AGENT {
		t.Fatalf("expected Claude author to be classified as AGENT, got %v", headCommit.Author.Kind)
	}
	if strings.Contains(headCommit.Body, "\r") {
		t.Fatalf("expected CRLF normalized in commit body, got %q", headCommit.Body)
	}
	if len(headCommit.Refs) != 3 {
		t.Fatalf("expected 3 parsed refs (main, origin/main, tag v3.0.0), got %+v", headCommit.Refs)
	}

	// Measure Deep Tail Page (cursor = "199900", limit = 200) -> O(1) slice index!
	tailPage, err := h.ListGitCommits(context.Background(), connect.NewRequest(&gitv1.ListGitCommitsRequest{
		RepoId: "repo-200k",
		Page:   &commonv1.PageRequest{Cursor: "199900", Limit: 200},
	}))
	if err != nil || len(tailPage.Msg.Commits) != 100 || tailPage.Msg.PageMeta.HasMore || !tailPage.Msg.PageMeta.HasEarlier {
		t.Fatalf("unexpected tail page: meta=%+v len=%d err=%v", tailPage.Msg.PageMeta, len(tailPage.Msg.Commits), err)
	}
}

func gitExec(t *testing.T, dir string, args ...string) {
	t.Helper()
	mp, err := proc.Start(context.Background(), proc.Spec{
		Path: "git",
		Args: args,
		Dir:  dir,
		Env: append(
			os.Environ(),
			"GIT_AUTHOR_NAME=Allay",
			"GIT_AUTHOR_EMAIL=allay@vantaloom.dev",
			"GIT_COMMITTER_NAME=Allay",
			"GIT_COMMITTER_EMAIL=allay@vantaloom.dev",
		),
	})
	if err != nil {
		t.Fatalf("start git %v: %v", args, err)
	}
	if err := mp.Wait(); err != nil {
		t.Fatalf("git %v failed: %v", args, err)
	}
}

func TestDepth3ScanPlainFoldersMergeConflictChaosAndSecurity(t *testing.T) {
	ctx := context.Background()

	// 1. Chaos: Machine without git installed -> returns `GIT_SCAN_STATE_NO_GIT` cleanly without crashing!
	noGitHandler := service.NewHandlerWithGitBinary("non-existent-git-binary-xyz-999", "")
	noGitScan, err := noGitHandler.ScanGitRepos(ctx, connect.NewRequest(&gitv1.ScanGitReposRequest{}))
	if err != nil || noGitScan.Msg.State != gitv1.GitScanState_GIT_SCAN_STATE_NO_GIT {
		t.Fatalf("expected NO_GIT state when git binary missing, got %+v err=%v", noGitScan, err)
	}

	// 2. Build a multi-folder workspace with:
	//    - `wsRoot`: top-level repo (`origin` = git@github.com:vantaloom/core.git) + nested repo at depth 2 (`packages/sub-repo` detached on tag `v1.2.0`)
	//    - `plainDir`: plain non-git folder
	base := t.TempDir()
	wsRoot := filepath.Join(base, "vantaloom-core")
	nestedRepo := filepath.Join(wsRoot, "packages", "sub-repo")
	ignoredRepo := filepath.Join(wsRoot, "node_modules", "ignored-pkg-repo")
	plainDir := filepath.Join(base, "design-notes")

	for _, d := range []string{wsRoot, nestedRepo, ignoredRepo, plainDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Init ignored repo inside `node_modules/` -> MUST be skipped!
	gitExec(t, ignoredRepo, "init")

	// Init nested repo & detach at tag `v1.2.0`
	gitExec(t, nestedRepo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(nestedRepo, "README.md"), []byte("# Sub\n"), 0o644)
	gitExec(t, nestedRepo, "add", ".")
	gitExec(t, nestedRepo, "commit", "-m", "init sub")
	gitExec(t, nestedRepo, "tag", "v1.2.0")
	gitExec(t, nestedRepo, "checkout", "--detach", "v1.2.0")

	// Init main repo with merge conflict!
	gitExec(t, wsRoot, "init", "-b", "main")
	gitExec(t, wsRoot, "remote", "add", "origin", "git@github.com:vantaloom/core.git")
	_ = os.WriteFile(filepath.Join(wsRoot, "conflict.ts"), []byte("export const x = 'base';\n"), 0o644)
	gitExec(t, wsRoot, "add", "conflict.ts")
	gitExec(t, wsRoot, "commit", "-m", "base commit")

	gitExec(t, wsRoot, "checkout", "-b", "feat-branch")
	_ = os.WriteFile(filepath.Join(wsRoot, "conflict.ts"), []byte("export const x = 'feat';\n"), 0o644)
	gitExec(t, wsRoot, "commit", "-am", "feat change")

	gitExec(t, wsRoot, "checkout", "main")
	_ = os.WriteFile(filepath.Join(wsRoot, "conflict.ts"), []byte("export const x = 'main';\n"), 0o644)
	gitExec(t, wsRoot, "commit", "-am", "main change")

	// Trigger real Git merge conflict (exit code 1 expected; pass GIT_AUTHOR/COMMITTER env for clean VMs without ~/.gitconfig)
	mergeProc, _ := proc.Start(ctx, proc.Spec{
		Path: "git",
		Args: []string{"merge", "feat-branch"},
		Dir:  wsRoot,
		Env: append(
			os.Environ(),
			"GIT_AUTHOR_NAME=Allay",
			"GIT_AUTHOR_EMAIL=allay@vantaloom.dev",
			"GIT_COMMITTER_NAME=Allay",
			"GIT_COMMITTER_EMAIL=allay@vantaloom.dev",
		),
	})
	_ = mergeProc.Wait()

	h := service.NewHandler("")
	scanRes, err := h.ScanGitRepos(ctx, connect.NewRequest(&gitv1.ScanGitReposRequest{
		Folders: []*gitv1.GitFolderInput{
			{WorkspaceRootId: "ws-1", Name: "vantaloom-core", Path: wsRoot},
			{WorkspaceRootId: "ws-2", Name: "design-notes", Path: plainDir},
		},
	}))
	if err != nil || scanRes.Msg.State != gitv1.GitScanState_GIT_SCAN_STATE_READY {
		t.Fatalf("ScanGitRepos failed: %+v err=%v", scanRes, err)
	}
	if len(scanRes.Msg.Repos) != 2 {
		t.Fatalf("expected 2 repos (main + nested, excluding node_modules), got %d: %+v", len(scanRes.Msg.Repos), scanRes.Msg.Repos)
	}
	if len(scanRes.Msg.PlainFolders) != 1 || scanRes.Msg.PlainFolders[0] != "design-notes" {
		t.Fatalf("expected plainFolders=[design-notes], got %+v", scanRes.Msg.PlainFolders)
	}

	mainRepo := scanRes.Msg.Repos[0]
	subRepo := scanRes.Msg.Repos[1]
	if mainRepo.Remote == nil || mainRepo.Remote.Host != "GitHub" || mainRepo.Remote.Slug != "vantaloom/core" {
		t.Fatalf("unexpected parsed remote: %+v", mainRepo.Remote)
	}
	// Verify proxy-rewritten remote URLs (e.g. cloud git-manager / corporate git mirrors) unwrap cleanly!
	proxyRem := service.ParseGitRemoteURL("origin", "https://git-manager.devin.ai/proxy/github.com/vantaloom/core.git")
	if proxyRem == nil || proxyRem.Host != "GitHub" || proxyRem.Slug != "vantaloom/core" {
		t.Fatalf("expected proxy remote to unwrap to GitHub vantaloom/core, got %+v", proxyRem)
	}
	if subRepo.Relative != "packages/sub-repo" {
		t.Fatalf("expected nested relative='packages/sub-repo', got %q", subRepo.Relative)
	}

	// Verify merge conflict detection on mainRepo
	stMain, err := h.GetGitStatus(ctx, connect.NewRequest(&gitv1.GetGitStatusRequest{RepoId: mainRepo.Id}))
	if err != nil || stMain.Msg.Operation == nil || stMain.Msg.Operation.Kind != gitv1.GitOperationKind_GIT_OPERATION_KIND_MERGE {
		t.Fatalf("expected in-progress MERGE operation, got %+v err=%v", stMain, err)
	}
	if len(stMain.Msg.Operation.Conflicts) != 1 || stMain.Msg.Operation.Conflicts[0] != "conflict.ts" {
		t.Fatalf("expected conflict.ts in conflicts, got %+v", stMain.Msg.Operation.Conflicts)
	}

	// Verify detached HEAD tag detection (`v1.2.0`) on subRepo
	stSub, err := h.GetGitStatus(ctx, connect.NewRequest(&gitv1.GetGitStatusRequest{RepoId: subRepo.Id}))
	if err != nil || stSub.Msg.Branch != "" || stSub.Msg.HeadTag != "v1.2.0" {
		t.Fatalf("expected detached HEAD at tag v1.2.0, got branch=%q headTag=%q err=%v", stSub.Msg.Branch, stSub.Msg.HeadTag, err)
	}

	// Verify branches, commit detail & diff, and security blocks against option injection (`--output=...`) & path escape
	brRes, err := h.ListGitBranches(ctx, connect.NewRequest(&gitv1.ListGitBranchesRequest{RepoId: mainRepo.Id}))
	if err != nil || len(brRes.Msg.Branches) != 2 {
		t.Fatalf("expected 2 branches, got %+v err=%v", brRes, err)
	}
	commitsRes, err := h.ListGitCommits(ctx, connect.NewRequest(&gitv1.ListGitCommitsRequest{RepoId: mainRepo.Id}))
	if err != nil || len(commitsRes.Msg.Commits) != 3 {
		t.Fatalf("expected 3 commits in mainRepo, got %+v err=%v", commitsRes, err)
	}
	detailRes, err := h.GetGitCommit(ctx, connect.NewRequest(&gitv1.GetGitCommitRequest{
		RepoId: mainRepo.Id,
		Hash:   commitsRes.Msg.Commits[0].Hash,
	}))
	if err != nil || !detailRes.Msg.Exists || len(detailRes.Msg.Files) != 1 {
		t.Fatalf("unexpected commit detail: %+v err=%v", detailRes, err)
	}
	cDiff, err := h.GetGitCommitDiff(ctx, connect.NewRequest(&gitv1.GetGitCommitDiffRequest{
		RepoId: mainRepo.Id,
		Hash:   commitsRes.Msg.Commits[0].Hash,
		Path:   "conflict.ts",
	}))
	if err != nil || !cDiff.Msg.Exists || !strings.Contains(cDiff.Msg.Diff, "+export const x =") {
		t.Fatalf("unexpected commit diff: %+v err=%v", cDiff, err)
	}

	// Security: reject git flag injection (`--upload-pack=...`) and `../` path traversal
	if _, flagErr := h.GetGitCommit(ctx, connect.NewRequest(&gitv1.GetGitCommitRequest{
		RepoId: mainRepo.Id,
		Hash:   "--output=pwned",
	})); flagErr == nil {
		t.Fatalf("SECURITY FAILURE: git flag injection ref was accepted!")
	}
	if _, escErr := h.GetGitWorkingDiff(ctx, connect.NewRequest(&gitv1.GetGitWorkingDiffRequest{
		RepoId: mainRepo.Id,
		Path:   "../../etc/passwd",
	})); escErr == nil {
		t.Fatalf("SECURITY FAILURE: path traversal in GetGitWorkingDiff was accepted!")
	}
}

func TestGitignoreSkipAndPersistentScanFileCache(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	dataDir := t.TempDir()

	wsRoot := filepath.Join(base, "vantaloom-ui")
	ignoredRefRepo := filepath.Join(wsRoot, "references", "third-party-clone")
	if err := os.MkdirAll(ignoredRefRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitExec(t, wsRoot, "init", "-b", "main")
	gitExec(t, wsRoot, "remote", "add", "origin", "https://github.com/Vantaloom/Vantaloom.git")
	_ = os.WriteFile(filepath.Join(wsRoot, ".gitignore"), []byte("/references/\n"), 0o644)
	gitExec(t, ignoredRefRepo, "init", "-b", "main")

	h1 := service.NewHandlerWithOptions(service.Options{DataDir: dataDir})
	res1, err := h1.ScanGitRepos(ctx, connect.NewRequest(&gitv1.ScanGitReposRequest{
		Folders: []*gitv1.GitFolderInput{{WorkspaceRootId: "ws-1", Name: "vantaloom-ui", Path: wsRoot}},
	}))
	if err != nil || len(res1.Msg.Repos) != 1 {
		t.Fatalf("expected 1 repo (skipping .gitignore'd references/), got %+v err=%v", res1, err)
	}

	cacheFile := filepath.Join(dataDir, "config", "git-scan-cache.json")
	if _, err := os.Stat(cacheFile); err != nil {
		t.Fatalf("expected persistent git-scan-cache.json on disk: %v", err)
	}

	// Simulate fresh backend restart loading persistent file cache
	h2 := service.NewHandlerWithOptions(service.Options{DataDir: dataDir})
	t0 := time.Now()
	res2, err := h2.ScanGitRepos(ctx, connect.NewRequest(&gitv1.ScanGitReposRequest{
		Folders: []*gitv1.GitFolderInput{{WorkspaceRootId: "ws-1", Name: "vantaloom-ui", Path: wsRoot}},
	}))
	elapsed := time.Since(t0)
	if err != nil || len(res2.Msg.Repos) != 1 || res2.Msg.Repos[0].Remote.GetSlug() != "Vantaloom/Vantaloom" {
		t.Fatalf("expected persistent cache hit with remote metadata, got %+v err=%v", res2, err)
	}
	t.Logf("Persistent disk scan cache hit served in %v", elapsed)
}

func TestEmptyFoldersScanNoCwdLeakCancelledProbeAndArenaFailFast(t *testing.T) {
	ctx := context.Background()
	h := service.NewHandler("")

	// 1. Empty Folders MUST return empty Repos (NEVER falling back to os.Getwd() or go.work!)
	emptyScan, err := h.ScanGitRepos(ctx, connect.NewRequest(&gitv1.ScanGitReposRequest{}))
	if err != nil {
		t.Fatalf("empty ScanGitRepos failed: %v", err)
	}
	if emptyScan.Msg.State != gitv1.GitScanState_GIT_SCAN_STATE_READY || len(emptyScan.Msg.Repos) != 0 {
		t.Fatalf("SECURITY FAILURE: empty Folders leaked repos: %+v", emptyScan.Msg)
	}

	// 2. Cancelled caller ctx during initial git probe MUST NOT permanently latch gitAvailable=false!
	gitFullPath, ok := proc.ResolveExecutable("git")
	if !ok {
		t.Skip("git binary not found")
	}
	probeHandler := service.NewHandlerWithGitBinary(gitFullPath, "")
	cancelledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	_, _ = probeHandler.ScanGitRepos(cancelledCtx, connect.NewRequest(&gitv1.ScanGitReposRequest{}))

	repoDir := t.TempDir()
	gitExec(t, repoDir, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n"), 0o644)
	gitExec(t, repoDir, "add", ".")
	gitExec(t, repoDir, "commit", "-m", "c1")

	recoveredScan, err := probeHandler.ScanGitRepos(ctx, connect.NewRequest(&gitv1.ScanGitReposRequest{
		Folders: []*gitv1.GitFolderInput{{WorkspaceRootId: "ws-probe", Name: "probe", Path: repoDir}},
	}))
	if err != nil || recoveredScan.Msg.State != gitv1.GitScanState_GIT_SCAN_STATE_READY || len(recoveredScan.Msg.Repos) != 1 {
		t.Fatalf("cancelled first ctx poisoned git availability cache: %+v err=%v", recoveredScan, err)
	}
	repoID := recoveredScan.Msg.Repos[0].Id

	// 3. Failed/cancelled git log in ensureCommitArena MUST return error and NEVER poison arena cache with 0 commits!
	if _, err := probeHandler.ListGitCommits(cancelledCtx, connect.NewRequest(&gitv1.ListGitCommitsRequest{
		RepoId: repoID,
	})); err == nil {
		t.Fatalf("expected cancelled ListGitCommits to fail, got nil")
	}
	validCommits, err := probeHandler.ListGitCommits(ctx, connect.NewRequest(&gitv1.ListGitCommitsRequest{
		RepoId: repoID,
	}))
	if err != nil || len(validCommits.Msg.Commits) != 1 {
		t.Fatalf("failed git log poisoned CommitArena cache: %+v err=%v", validCommits, err)
	}
	c1Hash := validCommits.Msg.Commits[0].Hash

	// 4. Nested branch `feature/foo/bar` commits & Git Worktree (`gitdir:` + `commondir`) MUST invalidate FastGitRefDiskStamp immediately!
	gitExec(t, repoDir, "checkout", "-b", "feature/foo/bar")
	_ = os.WriteFile(filepath.Join(repoDir, "nested.go"), []byte("package main\n"), 0o644)
	gitExec(t, repoDir, "add", ".")
	gitExec(t, repoDir, "commit", "-m", "nested branch commit")

	nestedCommits, err := probeHandler.ListGitCommits(ctx, connect.NewRequest(&gitv1.ListGitCommitsRequest{
		RepoId: repoID,
	}))
	if err != nil || len(nestedCommits.Msg.Commits) != 2 {
		t.Fatalf("nested refs/heads/feature/foo/bar commit did not invalidate stamp immediately: got %d commits err=%v",
			len(nestedCommits.Msg.GetCommits()), err)
	}

	// Create a real git worktree where `.git` is a `gitdir: ...` file with `commondir`
	wtDir := filepath.Join(t.TempDir(), "wt-linked")
	gitExec(t, repoDir, "worktree", "add", "-b", "wt/deep/branch", wtDir, "HEAD")
	stamp1 := service.FastGitRefDiskStamp(wtDir)
	if stamp1 == "" {
		t.Fatalf("expected non-empty FastGitRefDiskStamp for git worktree %s", wtDir)
	}
	wtScan, err := probeHandler.ScanGitRepos(ctx, connect.NewRequest(&gitv1.ScanGitReposRequest{
		Folders:     []*gitv1.GitFolderInput{{WorkspaceRootId: "ws-wt", Name: "wt-linked", Path: wtDir}},
		ForceRescan: true,
	}))
	if err != nil || len(wtScan.Msg.Repos) != 1 {
		t.Fatalf("worktree scan failed: %+v err=%v", wtScan, err)
	}
	wtID := wtScan.Msg.Repos[0].Id
	wtBefore, err := probeHandler.ListGitCommits(ctx, connect.NewRequest(&gitv1.ListGitCommitsRequest{RepoId: wtID}))
	if err != nil || len(wtBefore.Msg.Commits) != 2 {
		t.Fatalf("expected 2 commits in worktree initially, got %+v err=%v", wtBefore, err)
	}

	_ = os.WriteFile(filepath.Join(wtDir, "wt.txt"), []byte("from worktree\n"), 0o644)
	gitExec(t, wtDir, "add", ".")
	gitExec(t, wtDir, "commit", "-m", "worktree commit")
	stamp2 := service.FastGitRefDiskStamp(wtDir)
	if stamp2 == "" || stamp2 == stamp1 {
		t.Fatalf("expected worktree FastGitRefDiskStamp to change after commit: %q vs %q", stamp1, stamp2)
	}
	wtAfter, err := probeHandler.ListGitCommits(ctx, connect.NewRequest(&gitv1.ListGitCommitsRequest{RepoId: wtID}))
	if err != nil || len(wtAfter.Msg.Commits) != 3 {
		t.Fatalf("expected 3 commits in worktree immediately after commit, got %+v err=%v", wtAfter, err)
	}

	// 5. Corrupt `.git` MUST propagate real errors across status, history, branches, commit detail, and diff RPCs!
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: /nonexistent-broken-worktree-gitdir\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := probeHandler.GetGitStatus(ctx, connect.NewRequest(&gitv1.GetGitStatusRequest{RepoId: wtID})); err == nil {
		t.Fatalf("expected GetGitStatus to error on corrupt .git")
	}
	if _, err := probeHandler.ListGitCommits(ctx, connect.NewRequest(&gitv1.ListGitCommitsRequest{RepoId: wtID})); err == nil {
		t.Fatalf("expected ListGitCommits to error on corrupt .git")
	}
	if _, err := probeHandler.ListGitBranches(ctx, connect.NewRequest(&gitv1.ListGitBranchesRequest{RepoId: wtID})); err == nil {
		t.Fatalf("expected ListGitBranches to error on corrupt .git")
	}
	if _, err := probeHandler.GetGitCommit(ctx, connect.NewRequest(&gitv1.GetGitCommitRequest{RepoId: wtID, Hash: c1Hash})); err == nil {
		t.Fatalf("expected GetGitCommit to error on corrupt .git")
	}
	if _, err := probeHandler.GetGitCommitDiff(ctx, connect.NewRequest(&gitv1.GetGitCommitDiffRequest{RepoId: wtID, Hash: c1Hash, Path: "main.go"})); err == nil {
		t.Fatalf("expected GetGitCommitDiff to error on corrupt .git")
	}
	if _, err := probeHandler.GetGitWorkingDiff(ctx, connect.NewRequest(&gitv1.GetGitWorkingDiffRequest{RepoId: wtID, Path: "wt.txt"})); err == nil {
		t.Fatalf("expected GetGitWorkingDiff to error on corrupt .git")
	}
}
