package service

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	gitv1 "vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1"
	"vantaloom.dev/sdk/go/proc"
)

const (
	maxScanDepth = 3
	maxScanRepos = 64
	scanTimeout  = 3 * time.Second
)

var skippedScanDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	".next":        true,
	"out":          true,
	"dist":         true,
	"target":       true,
	".turbo":       true,
	".venv":        true,
	"__pycache__":  true,
	"bin-cache":    true,
}

func makeRepoID(absPath string) string {
	sum := sha1.Sum([]byte(strings.ToLower(filepath.Clean(absPath))))
	return "repo-" + strings.ToLower(filepath.Base(absPath)) + "-" + hex.EncodeToString(sum[:4])
}

// ParseGitRemoteURL extracts hosting provider (`GitHub` / `GitLab` / `Gitee` / hostname) and `owner/repo` slug.
func ParseGitRemoteURL(remoteName, rawURL string) *gitv1.GitRemoteInfo {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return nil
	}
	var host, pathPart string
	if strings.Contains(u, "://") {
		parsed, err := url.Parse(u)
		if err == nil {
			host = parsed.Hostname()
			pathPart = strings.Trim(parsed.Path, "/")
		}
	} else if colon := strings.IndexByte(u, ':'); colon > 0 && !strings.Contains(u[:colon], "/") && !strings.Contains(u[:colon], `\`) {
		// SCP-like SSH syntax: `git@github.com:owner/repo.git`
		hostPart := u[:colon]
		if at := strings.LastIndexByte(hostPart, '@'); at >= 0 {
			hostPart = hostPart[at+1:]
		}
		host = hostPart
		pathPart = strings.Trim(u[colon+1:], "/")
	}

	pathPart = strings.TrimSuffix(pathPart, ".git")
	// Unwrap transparent git mirrors/proxies such as `https://git-manager.devin.ai/proxy/github.com/org/repo(.git)`
	if afterProxy, ok := strings.CutPrefix(pathPart, "proxy/"); ok {
		if slash := strings.IndexByte(afterProxy, '/'); slash > 0 {
			candHost := afterProxy[:slash]
			candSlug := strings.Trim(afterProxy[slash+1:], "/")
			if strings.ContainsRune(candHost, '.') && candSlug != "" {
				host = candHost
				pathPart = candSlug
			}
		}
	}

	hostLower := strings.ToLower(host)
	hostLabel := host
	switch {
	case strings.Contains(hostLower, "github"):
		hostLabel = "GitHub"
	case strings.Contains(hostLower, "gitlab"):
		hostLabel = "GitLab"
	case strings.Contains(hostLower, "gitee"):
		hostLabel = "Gitee"
	case strings.Contains(hostLower, "bitbucket"):
		hostLabel = "Bitbucket"
	case hostLabel == "":
		hostLabel = "自建"
	}

	return &gitv1.GitRemoteInfo{
		Name: remoteName,
		Host: hostLabel,
		Slug: pathPart,
		Url:  u,
	}
}

var gitBinaryCache sync.Map // map[string]bool (caches positive availability only)

type gitExecError struct {
	args   []string
	stderr string
	cause  error
}

func (e *gitExecError) Error() string {
	if e.stderr != "" {
		return fmt.Sprintf("git %v: %v (%s)", e.args, e.cause, e.stderr)
	}
	return fmt.Sprintf("git %v: %v", e.args, e.cause)
}

func (e *gitExecError) Unwrap() error { return e.cause }

func gitConnectCode(err error) connect.Code {
	switch {
	case err == nil:
		return connect.CodeInternal
	case errors.Is(err, ErrInvalidRef):
		return connect.CodeInvalidArgument
	case errors.Is(err, ErrRepoNotFound):
		return connect.CodeNotFound
	case errors.Is(err, ErrPathEscape):
		return connect.CodePermissionDenied
	case errors.Is(err, context.Canceled):
		return connect.CodeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return connect.CodeDeadlineExceeded
	case errors.Is(err, os.ErrPermission) || os.IsPermission(err):
		return connect.CodePermissionDenied
	}
	var gErr *gitExecError
	if errors.As(err, &gErr) {
		low := strings.ToLower(gErr.stderr)
		for _, m := range []string{"invalid object name", "bad object", "unknown revision", "bad revision"} {
			if strings.Contains(low, m) {
				return connect.CodeNotFound
			}
		}
	}
	return connect.CodeInternal
}

func checkGitInstalled(_ context.Context, gitBin string) bool {
	if cached, ok := gitBinaryCache.Load(gitBin); ok && cached.(bool) {
		return true
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mp, err := proc.Start(probeCtx, proc.Spec{
		Path: gitBin,
		Args: []string{"--version"},
	})
	if err != nil || mp.Wait() != nil {
		// Never latch false permanently in gitBinaryCache!
		return false
	}
	gitBinaryCache.Store(gitBin, true)
	return true
}

func runGit(ctx context.Context, gitBin string, repoDir string, args ...string) ([]byte, error) {
	cCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	var stdout, stderr bytes.Buffer
	fullArgs := append([]string{"-c", "core.quotepath=false"}, args...)
	mp, err := proc.Start(cCtx, proc.Spec{
		Path:   gitBin,
		Args:   fullArgs,
		Dir:    repoDir,
		Env:    append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C"),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		if cCtx.Err() != nil {
			return nil, cCtx.Err()
		}
		return nil, &gitExecError{args: args, stderr: strings.TrimSpace(stderr.String()), cause: err}
	}
	if err := mp.Wait(); err != nil {
		if cCtx.Err() != nil {
			return nil, cCtx.Err()
		}
		return nil, &gitExecError{args: args, stderr: strings.TrimSpace(stderr.String()), cause: err}
	}
	return stdout.Bytes(), nil
}

func hasDotGitMarker(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

// resolveDotGitConfigPath resolves `<repoDir>/.git/config` in pure Go (supporting worktree/submodule `.git` files).
func resolveDotGitConfigPath(repoDir string) string {
	dotGit := filepath.Join(repoDir, ".git")
	st, err := os.Lstat(dotGit)
	if err != nil {
		return ""
	}
	gitDir := dotGit
	if !st.IsDir() {
		raw, rErr := os.ReadFile(dotGit)
		if rErr != nil {
			return ""
		}
		line := strings.TrimSpace(string(raw))
		after, ok := strings.CutPrefix(line, "gitdir:")
		if !ok {
			return ""
		}
		gd := strings.TrimSpace(after)
		if !filepath.IsAbs(gd) {
			gd = filepath.Join(repoDir, filepath.FromSlash(gd))
		}
		gitDir = filepath.Clean(gd)
		if commonRaw, cErr := os.ReadFile(filepath.Join(gitDir, "commondir")); cErr == nil {
			cd := strings.TrimSpace(string(commonRaw))
			if cd != "" {
				if !filepath.IsAbs(cd) {
					cd = filepath.Join(gitDir, filepath.FromSlash(cd))
				}
				gitDir = filepath.Clean(cd)
			}
		}
	}
	return filepath.Join(gitDir, "config")
}

// readOriginRemoteFast parses `[remote "origin"] url = ...` directly from `.git/config` in ~20µs (zero subprocesses!).
func readOriginRemoteFast(ctx context.Context, gitBin string, repoDir string) *gitv1.GitRemoteInfo {
	cfgPath := resolveDotGitConfigPath(repoDir)
	if cfgPath != "" {
		if raw, err := os.ReadFile(cfgPath); err == nil {
			inOrigin := false
			hasInclude := false
			for _, line := range strings.Split(string(raw), "\n") {
				t := strings.TrimSpace(line)
				if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") {
					continue
				}
				if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
					sec := strings.ToLower(strings.TrimSpace(t[1 : len(t)-1]))
					inOrigin = sec == `remote "origin"` || sec == "remote 'origin'"
					if strings.HasPrefix(sec, "include") {
						hasInclude = true
					}
					continue
				}
				if inOrigin {
					if k, v, ok := strings.Cut(t, "="); ok && strings.EqualFold(strings.TrimSpace(k), "url") {
						u := strings.Trim(strings.TrimSpace(v), `"`)
						if u != "" {
							return ParseGitRemoteURL("origin", u)
						}
					}
				}
			}
			if !hasInclude {
				return nil
			}
		}
	}
	if remOut, rErr := runGit(ctx, gitBin, repoDir, "remote", "get-url", "origin"); rErr == nil {
		return ParseGitRemoteURL("origin", string(remOut))
	}
	return nil
}

// loadRepoRootIgnoredDirs extracts literal ignored directory names from `<repoDir>/.gitignore`
// so cloned reference/archive folders ignored by the parent repo do not trigger unwanted deep scans.
func loadRepoRootIgnoredDirs(repoDir string) map[string]bool {
	raw, err := os.ReadFile(filepath.Join(repoDir, ".gitignore"))
	if err != nil || len(raw) == 0 {
		return nil
	}
	var out map[string]bool
	for _, line := range strings.Split(string(raw), "\n") {
		p := strings.TrimSpace(line)
		if p == "" || strings.HasPrefix(p, "#") || strings.HasPrefix(p, "!") {
			continue
		}
		p = strings.TrimPrefix(p, "/")
		p = strings.TrimSuffix(p, "/**")
		p = strings.TrimSuffix(p, "/*")
		p = strings.TrimSuffix(p, "/")
		if p == "" || strings.ContainsAny(p, "*?[") {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[p] = true
	}
	return out
}

// scanFoldersDepth3 scans each input folder (and nested repos up to depth 3) concurrently within a 3s budget.
func scanFoldersDepth3(ctx context.Context, gitBin string, folders []*gitv1.GitFolderInput) (repos []*gitv1.GitRepoItem, plainFolders []string) {
	sCtx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()

	type folderResult struct {
		order int
		name  string
		repos []*gitv1.GitRepoItem
	}

	results := make([]folderResult, len(folders))
	var wg sync.WaitGroup
	var totalFound int
	var mu sync.Mutex

	for idx, f := range folders {
		wg.Add(1)
		go func(i int, inp *gitv1.GitFolderInput) {
			defer wg.Done()
			absRoot, err := filepath.Abs(strings.TrimSpace(inp.Path))
			folderLabel := inp.Name
			if folderLabel == "" {
				folderLabel = filepath.Base(absRoot)
			}
			if err != nil {
				results[i] = folderResult{order: i, name: folderLabel}
				return
			}
			st, err := os.Stat(absRoot)
			if err != nil || !st.IsDir() {
				results[i] = folderResult{order: i, name: folderLabel}
				return
			}

			var localRepos []*gitv1.GitRepoItem
			var walk func(curAbs string, relSlash string, depth int, repoIgnores map[string]bool)
			walk = func(curAbs string, relSlash string, depth int, repoIgnores map[string]bool) {
				if sCtx.Err() != nil {
					return
				}
				mu.Lock()
				overCap := totalFound >= maxScanRepos
				mu.Unlock()
				if overCap {
					return
				}

				if hasDotGitMarker(curAbs) {
					if ignores := loadRepoRootIgnoredDirs(curAbs); len(ignores) > 0 {
						merged := make(map[string]bool, len(repoIgnores)+len(ignores))
						for k, v := range repoIgnores {
							merged[k] = v
						}
						for k, v := range ignores {
							merged[k] = v
						}
						repoIgnores = merged
					}
					mu.Lock()
					if totalFound < maxScanRepos {
						totalFound++
						mu.Unlock()

						remote := readOriginRemoteFast(sCtx, gitBin, curAbs)
						wsRoot := ""
						if relSlash == "" {
							wsRoot = inp.WorkspaceRootId
						}
						localRepos = append(localRepos, &gitv1.GitRepoItem{
							Id:            makeRepoID(curAbs),
							Name:          filepath.Base(curAbs),
							Path:          curAbs,
							Folder:        folderLabel,
							Relative:      relSlash,
							Remote:        remote,
							WorkspaceRoot: wsRoot,
						})
					} else {
						mu.Unlock()
						return
					}
				}

				if depth >= maxScanDepth {
					return
				}

				entries, rErr := os.ReadDir(curAbs)
				if rErr != nil {
					return
				}
				for _, e := range entries {
					if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
						continue
					}
					name := e.Name()
					if skippedScanDirs[name] {
						continue
					}
					nextRel := name
					if relSlash != "" {
						nextRel = relSlash + "/" + name
					}
					if repoIgnores != nil && (repoIgnores[name] || repoIgnores[nextRel]) {
						continue
					}
					walk(filepath.Join(curAbs, name), nextRel, depth+1, repoIgnores)
				}
			}

			walk(absRoot, "", 0, nil)

			// If `absRoot` itself is a subdirectory inside an enclosing Git repo (and had no `.git` inside it), resolve `rev-parse --show-toplevel`!
			if len(localRepos) == 0 {
				if topOut, tErr := runGit(sCtx, gitBin, absRoot, "rev-parse", "--show-toplevel"); tErr == nil {
					topAbs := filepath.Clean(strings.TrimSpace(string(topOut)))
					if topAbs != "" {
						remote := readOriginRemoteFast(sCtx, gitBin, topAbs)
						localRepos = append(localRepos, &gitv1.GitRepoItem{
							Id:            makeRepoID(topAbs),
							Name:          filepath.Base(topAbs),
							Path:          topAbs,
							Folder:        folderLabel,
							Relative:      "",
							Remote:        remote,
							WorkspaceRoot: inp.WorkspaceRootId,
						})
					}
				}
			}

			slices.SortFunc(localRepos, func(a, b *gitv1.GitRepoItem) int {
				return strings.Compare(a.Relative, b.Relative)
			})
			results[i] = folderResult{order: i, name: folderLabel, repos: localRepos}
		}(idx, f)
	}
	wg.Wait()

	seenRepoIDs := make(map[string]bool)
	for _, fr := range results {
		if len(fr.repos) == 0 {
			if fr.name != "" {
				plainFolders = append(plainFolders, fr.name)
			}
			continue
		}
		for _, rp := range fr.repos {
			if !seenRepoIDs[rp.Id] {
				seenRepoIDs[rp.Id] = true
				repos = append(repos, rp)
			}
		}
	}
	return repos, plainFolders
}
