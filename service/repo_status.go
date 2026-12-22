package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	gitv1 "vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1"
	"vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1/git_reposv1connect"
	"vantaloom.dev/sdk/go/node"
)

type trackedRepo struct {
	itemPtr        atomic.Pointer[gitv1.GitRepoItem]
	fastArena      atomic.Pointer[CommitArena]
	lastVerifiedNs atomic.Int64
	lastDiskStamp  string
	arenaMu        sync.Mutex
	arena          *CommitArena
}

func (tr *trackedRepo) repoPath() string {
	if it := tr.itemPtr.Load(); it != nil {
		return it.Path
	}
	return ""
}

// Options configures `GitReposService`.
type Options struct{ GitBin, NodeID string }

// Handler implements `git_reposv1connect.GitReposServiceHandler`.
type Handler struct {
	git_reposv1connect.UnimplementedGitReposServiceHandler
	gitBin string
	nodeID string
	mu     sync.RWMutex
	repos  map[string]*trackedRepo
}

func NewHandler(_ string) *Handler { return NewHandlerWithOptions(Options{}) }
func NewHandlerWithGitBinary(gitBin string, _ string) *Handler {
	return NewHandlerWithOptions(Options{GitBin: gitBin})
}

func NewHandlerWithOptions(opts Options) *Handler {
	gitBin := strings.TrimSpace(opts.GitBin)
	if gitBin == "" {
		gitBin = "git"
	}
	nID := strings.TrimSpace(opts.NodeID)
	if nID == "" {
		nID = node.LocalID
	}
	return &Handler{gitBin: gitBin, nodeID: nID, repos: make(map[string]*trackedRepo)}
}

func (h *Handler) effectiveNodeID() string {
	if id := strings.TrimSpace(h.nodeID); id != "" {
		return id
	}
	return node.LocalID
}

// RegisterSyntheticCommitArena injects a pre-parsed pointer-free `CommitArena` (e.g. 200,000 commits)
// for deterministic extreme-scale benchmarks.
func (h *Handler) RegisterSyntheticCommitArena(repoID, name, displayPath string, ca *CommitArena) {
	tr := &trackedRepo{arena: ca}
	tr.itemPtr.Store(&gitv1.GitRepoItem{
		Id: repoID, Name: name, Path: displayPath, Folder: name, NodeId: h.effectiveNodeID(),
	})
	tr.fastArena.Store(ca)
	h.mu.Lock()
	h.repos[repoID] = tr
	h.mu.Unlock()
}

func (h *Handler) getRepo(repoID string) (*trackedRepo, error) {
	h.mu.RLock()
	tr, ok := h.repos[repoID]
	h.mu.RUnlock()
	if !ok {
		return nil, ErrRepoNotFound
	}
	return tr, nil
}

func (h *Handler) ScanGitRepos(ctx context.Context, req *connect.Request[gitv1.ScanGitReposRequest]) (*connect.Response[gitv1.ScanGitReposResponse], error) {
	if !checkGitInstalled(ctx, h.gitBin) {
		return connect.NewResponse(&gitv1.ScanGitReposResponse{
			State: gitv1.GitScanState_GIT_SCAN_STATE_NO_GIT, ScannedAtUnixMs: time.Now().UnixMilli(),
		}), nil
	}
	var inputs []*gitv1.GitFolderInput
	for _, inp := range req.Msg.Folders {
		if inp != nil && strings.TrimSpace(inp.Path) != "" {
			inputs = append(inputs, inp)
		}
	}
	// NEVER fall back to os.Getwd() or expose Vantaloom's own source directory when Folders is empty!
	if len(inputs) == 0 {
		return connect.NewResponse(&gitv1.ScanGitReposResponse{
			State: gitv1.GitScanState_GIT_SCAN_STATE_READY, Repos: nil, ScannedAtUnixMs: time.Now().UnixMilli(),
		}), nil
	}

	type scanResult struct {
		repos []*gitv1.GitRepoItem
		plain []string
	}
	sCtx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	done := make(chan scanResult, 1)
	go func() { // a dead network drive can hold a directory read for minutes, whatever the context says
		repos, plain := scanFolders(sCtx, h.gitBin, inputs)
		done <- scanResult{repos, plain}
	}()
	var res scanResult
	select {
	case res = <-done:
	case <-sCtx.Done():
	}
	if err := sCtx.Err(); err != nil {
		// What was found so far would pass for everything there is.
		return nil, connect.NewError(gitConnectCode(err), fmt.Errorf("git-repos: scan not finished: %w", err))
	}

	for _, rp := range res.repos {
		rp.NodeId = h.effectiveNodeID()
	}
	h.registerScannedRepos(res.repos)
	return connect.NewResponse(&gitv1.ScanGitReposResponse{
		State: gitv1.GitScanState_GIT_SCAN_STATE_READY, Repos: res.repos, PlainFolders: res.plain, ScannedAtUnixMs: time.Now().UnixMilli(),
	}), nil
}

func (h *Handler) registerScannedRepos(repos []*gitv1.GitRepoItem) {
	h.mu.Lock()
	for _, rp := range repos {
		if existing, ok := h.repos[rp.Id]; ok {
			existing.itemPtr.Store(rp)
		} else {
			tr := &trackedRepo{}
			tr.itemPtr.Store(rp)
			h.repos[rp.Id] = tr
		}
	}
	h.mu.Unlock()
}

func resolveGitDirStrict(ctx context.Context, gitBin, repoPath string) (string, error) {
	out, err := runGit(ctx, gitBin, repoPath, "rev-parse", "--git-dir")
	if err != nil {
		return "", err
	}
	gd := strings.TrimSpace(string(out))
	if !filepath.IsAbs(gd) {
		gd = filepath.Join(repoPath, gd)
	}
	return gd, nil
}

func (h *Handler) GetGitStatus(ctx context.Context, req *connect.Request[gitv1.GetGitStatusRequest]) (*connect.Response[gitv1.GetGitStatusResponse], error) {
	tr, err := h.getRepo(req.Msg.RepoId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	repoPath := tr.repoPath()
	st, sErr := os.Stat(repoPath)
	if sErr != nil {
		if errors.Is(sErr, os.ErrNotExist) {
			return connect.NewResponse(&gitv1.GetGitStatusResponse{Exists: false}), nil
		}
		return nil, connect.NewError(gitConnectCode(sErr), sErr)
	}
	if !st.IsDir() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("repository path is not a directory: %s", repoPath))
	}
	gitDir, gdErr := resolveGitDirStrict(ctx, h.gitBin, repoPath)
	if gdErr != nil {
		return nil, connect.NewError(gitConnectCode(gdErr), gdErr)
	}

	gitTrim := func(args ...string) (string, bool) {
		out, gErr := runGit(ctx, h.gitBin, repoPath, args...)
		if gErr != nil {
			return "", false
		}
		return strings.TrimSpace(string(out)), true
	}

	head, _ := gitTrim("rev-parse", "--verify", "HEAD")
	branch, _ := gitTrim("symbolic-ref", "--quiet", "--short", "HEAD")
	var headTag string
	if branch == "" && head != "" {
		headTag, _ = gitTrim("describe", "--exact-match", "--tags", "HEAD")
	}

	defaultBranch := "main"
	if ref, ok := gitTrim("symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); ok {
		defaultBranch = strings.TrimPrefix(ref, "origin/")
	} else if _, ok := gitTrim("show-ref", "--verify", "--quiet", "refs/heads/main"); !ok {
		if _, okMaster := gitTrim("show-ref", "--verify", "--quiet", "refs/heads/master"); okMaster {
			defaultBranch = "master"
		}
	}

	var upstream, baseBranch string
	var unpushed, incoming []string
	if branch != "" && head != "" {
		upstream, _ = gitTrim("rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
		if upstream != "" {
			upOut, e1 := runGit(ctx, h.gitBin, repoPath, "rev-list", upstream+"..HEAD")
			if e1 != nil {
				return nil, connect.NewError(gitConnectCode(e1), e1)
			}
			inOut, e2 := runGit(ctx, h.gitBin, repoPath, "rev-list", "HEAD.."+upstream)
			if e2 != nil {
				return nil, connect.NewError(gitConnectCode(e2), e2)
			}
			unpushed, incoming = splitNonEmptyLines(upOut), splitNonEmptyLines(inOut)
		}
	}
	if branch != "" && branch != defaultBranch {
		if rfOut, rfErr := runGit(ctx, h.gitBin, repoPath, "reflog", "show", "--format=%gs", branch); rfErr == nil {
			if lines := splitNonEmptyLines(rfOut); len(lines) > 0 {
				if after, ok := strings.CutPrefix(lines[len(lines)-1], "branch: Created from "); ok && after != "HEAD" {
					baseBranch = strings.TrimPrefix(strings.TrimSpace(after), "refs/heads/")
				}
			}
		}
	}

	changes, cErr := collectWorkingChanges(ctx, h.gitBin, repoPath, head != "")
	if cErr != nil {
		return nil, connect.NewError(gitConnectCode(cErr), cErr)
	}
	op, opErr := detectOngoingOperation(ctx, h.gitBin, repoPath, gitDir)
	if opErr != nil {
		return nil, connect.NewError(gitConnectCode(opErr), opErr)
	}
	return connect.NewResponse(&gitv1.GetGitStatusResponse{
		Exists: true, Branch: branch, Head: head, HeadTag: headTag,
		Upstream: upstream, Ahead: uint32(len(unpushed)), Behind: uint32(len(incoming)),
		Unpushed: unpushed, Incoming: incoming, DefaultBranch: defaultBranch,
		Base: baseBranch, Changes: changes, Operation: op,
	}), nil
}
