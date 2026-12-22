package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	gitv1 "vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1"
	"vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1/git_reposv1connect"
	"vantaloom.dev/sdk/go/config"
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

type scanCacheEntry struct {
	atNs int64
	resp *gitv1.ScanGitReposResponse
}
type scanCall struct {
	done chan struct{}
	resp *gitv1.ScanGitReposResponse
}
type persistedRemote struct {
	Name string `json:"name"`
	Host string `json:"host"`
	Slug string `json:"slug"`
	URL  string `json:"url"`
}
type persistedRepo struct {
	ID       string           `json:"id"`
	Name     string           `json:"name"`
	Path     string           `json:"path"`
	Relative string           `json:"relative,omitempty"`
	Remote   *persistedRemote `json:"remote,omitempty"`
}
type persistedFolderScan struct {
	Stamp       string          `json:"stamp"`
	ScannedAtMs int64           `json:"scannedAtMs"`
	Repos       []persistedRepo `json:"repos"`
}
type persistedScanStore struct {
	Folders map[string]persistedFolderScan `json:"folders"`
}

func folderQuickStamp(absDir string) (string, bool) {
	st, err := os.Stat(absDir)
	if err != nil || !st.IsDir() {
		return "", false
	}
	var giMtime, dotGitMtime int64
	if giSt, gErr := os.Stat(filepath.Join(absDir, ".gitignore")); gErr == nil {
		giMtime = giSt.ModTime().UnixNano()
	}
	if dgSt, dErr := os.Lstat(filepath.Join(absDir, ".git")); dErr == nil {
		dotGitMtime = dgSt.ModTime().UnixNano()
	}
	return strconv.FormatInt(st.ModTime().UnixNano(), 36) + ":" + strconv.FormatInt(giMtime, 36) + ":" + strconv.FormatInt(dotGitMtime, 36), true
}

// Options configures `GitReposService`.
type Options struct{ GitBin, DataDir, NodeID string }

// Handler implements `git_reposv1connect.GitReposServiceHandler`.
type Handler struct {
	git_reposv1connect.UnimplementedGitReposServiceHandler
	gitBin       string
	nodeID       string
	diskCache    *config.Store[persistedScanStore]
	mu           sync.RWMutex
	repos        map[string]*trackedRepo
	scanMu       sync.Mutex
	scanCache    map[string]scanCacheEntry
	scanInflight map[string]*scanCall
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
	var diskStore *config.Store[persistedScanStore]
	if strings.TrimSpace(opts.DataDir) != "" {
		if st, err := config.LoadStore(
			filepath.Join(opts.DataDir, "config", "git-scan-cache.json"),
			persistedScanStore{Folders: map[string]persistedFolderScan{}},
		); err == nil {
			diskStore = st
		}
	}
	nID := strings.TrimSpace(opts.NodeID)
	if nID == "" {
		nID = node.LocalID
	}
	return &Handler{
		gitBin: gitBin, nodeID: nID, diskCache: diskStore,
		repos: make(map[string]*trackedRepo), scanCache: make(map[string]scanCacheEntry), scanInflight: make(map[string]*scanCall),
	}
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

	var keyBuf strings.Builder
	for _, inp := range inputs {
		keyBuf.WriteString(inp.WorkspaceRootId + ":" + inp.Path + ";")
	}
	scanKey := keyBuf.String()

	h.scanMu.Lock()
	if !req.Msg.ForceRescan {
		if cached, ok := h.scanCache[scanKey]; ok && time.Now().UnixNano()-cached.atNs < int64(2500*time.Millisecond) {
			h.scanMu.Unlock()
			return connect.NewResponse(cached.resp), nil
		}
		if inflight, ok := h.scanInflight[scanKey]; ok {
			h.scanMu.Unlock()
			select {
			case <-inflight.done:
				return connect.NewResponse(inflight.resp), nil
			case <-ctx.Done():
				return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
			}
		}
	}
	call := &scanCall{done: make(chan struct{})}
	h.scanInflight[scanKey] = call
	h.scanMu.Unlock()

	finishCall := func(resp *gitv1.ScanGitReposResponse) (*connect.Response[gitv1.ScanGitReposResponse], error) {
		nID := h.effectiveNodeID()
		for _, rp := range resp.Repos {
			if rp != nil {
				rp.NodeId = nID
			}
		}
		h.scanMu.Lock()
		h.scanCache[scanKey] = scanCacheEntry{atNs: time.Now().UnixNano(), resp: resp}
		call.resp = resp
		delete(h.scanInflight, scanKey)
		close(call.done)
		h.scanMu.Unlock()
		return connect.NewResponse(resp), nil
	}

	if !req.Msg.ForceRescan && h.diskCache != nil {
		if diskResp, hit := h.tryLoadFromDiskCache(inputs); hit {
			h.registerScannedRepos(diskResp.Repos)
			return finishCall(diskResp)
		}
	}

	repos, plain := scanFoldersDepth3(ctx, h.gitBin, inputs)
	h.registerScannedRepos(repos)

	nowMs := time.Now().UnixMilli()
	built := &gitv1.ScanGitReposResponse{
		State: gitv1.GitScanState_GIT_SCAN_STATE_READY, Repos: repos, PlainFolders: plain, ScannedAtUnixMs: nowMs,
	}
	if h.diskCache != nil {
		h.saveToDiskCache(inputs, repos, nowMs)
	}
	return finishCall(built)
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

func (h *Handler) tryLoadFromDiskCache(inputs []*gitv1.GitFolderInput) (*gitv1.ScanGitReposResponse, bool) {
	cur, _ := h.diskCache.Get()
	if len(cur.Folders) == 0 {
		return nil, false
	}
	var repos []*gitv1.GitRepoItem
	var plain []string
	seen := make(map[string]bool)
	var latestMs int64

	for _, inp := range inputs {
		absRoot, err := filepath.Abs(strings.TrimSpace(inp.Path))
		if err != nil {
			return nil, false
		}
		stamp, exists := folderQuickStamp(absRoot)
		entry, ok := cur.Folders[strings.ToLower(filepath.Clean(absRoot))]
		if !exists || !ok || entry.Stamp != stamp {
			return nil, false
		}
		latestMs = max(latestMs, entry.ScannedAtMs)
		folderLabel := inp.Name
		if folderLabel == "" {
			folderLabel = filepath.Base(absRoot)
		}
		if len(entry.Repos) == 0 {
			if folderLabel != "" {
				plain = append(plain, folderLabel)
			}
			continue
		}
		for _, pr := range entry.Repos {
			if _, sErr := os.Lstat(filepath.Join(pr.Path, ".git")); sErr != nil {
				return nil, false
			}
			if seen[pr.ID] {
				continue
			}
			seen[pr.ID] = true
			var rem *gitv1.GitRemoteInfo
			if pr.Remote != nil {
				rem = &gitv1.GitRemoteInfo{Name: pr.Remote.Name, Host: pr.Remote.Host, Slug: pr.Remote.Slug, Url: pr.Remote.URL}
			}
			wsRoot := ""
			if pr.Relative == "" {
				wsRoot = inp.WorkspaceRootId
			}
			repos = append(repos, &gitv1.GitRepoItem{
				Id: pr.ID, Name: pr.Name, Path: pr.Path, Folder: folderLabel,
				Relative: pr.Relative, Remote: rem, WorkspaceRoot: wsRoot,
			})
		}
	}
	return &gitv1.ScanGitReposResponse{
		State: gitv1.GitScanState_GIT_SCAN_STATE_READY, Repos: repos, PlainFolders: plain, ScannedAtUnixMs: latestMs,
	}, true
}

func (h *Handler) saveToDiskCache(inputs []*gitv1.GitFolderInput, repos []*gitv1.GitRepoItem, nowMs int64) {
	updates := make(map[string]persistedFolderScan, len(inputs))
	for _, inp := range inputs {
		absRoot, err := filepath.Abs(strings.TrimSpace(inp.Path))
		stamp, exists := folderQuickStamp(absRoot)
		if err != nil || !exists {
			continue
		}
		folderLabel := inp.Name
		if folderLabel == "" {
			folderLabel = filepath.Base(absRoot)
		}
		var list []persistedRepo
		for _, rp := range repos {
			if rp.Folder != folderLabel && !strings.HasPrefix(strings.ToLower(rp.Path), strings.ToLower(absRoot)) {
				continue
			}
			var rem *persistedRemote
			if rp.Remote != nil {
				rem = &persistedRemote{Name: rp.Remote.Name, Host: rp.Remote.Host, Slug: rp.Remote.Slug, URL: rp.Remote.Url}
			}
			list = append(list, persistedRepo{ID: rp.Id, Name: rp.Name, Path: rp.Path, Relative: rp.Relative, Remote: rem})
		}
		updates[strings.ToLower(filepath.Clean(absRoot))] = persistedFolderScan{Stamp: stamp, ScannedAtMs: nowMs, Repos: list}
	}
	if len(updates) == 0 {
		return
	}
	_, _, _ = h.diskCache.Update(0, func(s persistedScanStore) (persistedScanStore, error) {
		if s.Folders == nil {
			s.Folders = make(map[string]persistedFolderScan, len(updates))
		}
		for k, v := range updates {
			s.Folders[k] = v
		}
		return s, nil
	})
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
