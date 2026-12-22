package service

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"

	gitv1 "vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1"
	"vantaloom.dev/sdk/go/proc"
)

const (
	maxScanDepth   = 3
	maxScanRepos   = 64
	maxScanWorkers = 16

	// gitTimeout only stops a git that hangs. Reading a large repository from a cold disk can take tens of seconds.
	gitTimeout = 2 * time.Minute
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
	cCtx, cancel := context.WithTimeout(ctx, gitTimeout)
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
	return validUTF8(stdout.Bytes()), nil
}

// validUTF8 replaces bytes that are not UTF-8, such as a GBK source file in a diff: protobuf strings cannot carry them.
// Each byte is replaced on its own, so that a changed line does not end up looking the same as before.
func validUTF8(b []byte) []byte {
	if utf8.Valid(b) {
		return b
	}
	return bytes.Map(func(r rune) rune { return r }, b)
}

// readOriginRemoteFast parses `[remote "origin"] url = ...` directly from `.git/config` in ~20µs (zero subprocesses!).
func readOriginRemoteFast(ctx context.Context, gitBin string, repoDir string) *gitv1.GitRemoteInfo {
	if _, commonDir, ok := resolveGitDirsPureGo(repoDir); ok {
		if raw, err := os.ReadFile(filepath.Join(commonDir, "config")); err == nil {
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

// foundRepo is one repository below a scanned folder, by its path and its slash path relative to that folder.
type foundRepo struct{ path, relative string }

// walkRepos lists the repositories in root and up to maxScanDepth levels below it. workers holds the extra goroutines
// all folders of a scan may use together. When they are taken, a folder is read by the goroutine that found it.
func walkRepos(ctx context.Context, root string, workers chan struct{}) []foundRepo {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		found []foundRepo
	)
	var visit func(dir, relative string, depth int, ignores map[string]bool)
	visit = func(dir, relative string, depth int, ignores map[string]bool) {
		if ctx.Err() != nil {
			return
		}
		var entries []os.DirEntry
		isRepo := false
		if depth < maxScanDepth {
			// A folder that cannot be read (no permission, removed meanwhile) has nothing to show.
			entries, _ = os.ReadDir(dir)
			isRepo = slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == ".git" })
		} else {
			isRepo = fileOrDirExists(filepath.Join(dir, ".git"))
		}
		if isRepo {
			mu.Lock()
			found = append(found, foundRepo{path: dir, relative: relative})
			mu.Unlock()
			if own := loadRepoRootIgnoredDirs(dir); len(own) > 0 {
				ignores = maps.Clone(ignores)
				if ignores == nil {
					ignores = own
				} else {
					maps.Copy(ignores, own)
				}
			}
		}
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() || skippedScanDirs[name] { // links, Windows junctions included, are not IsDir
				continue
			}
			next := name
			if relative != "" {
				next = relative + "/" + name
			}
			if ignores[name] || ignores[next] {
				continue
			}
			child := filepath.Join(dir, name)
			select {
			case workers <- struct{}{}:
				wg.Go(func() {
					defer func() { <-workers }()
					visit(child, next, depth+1, ignores)
				})
			default:
				visit(child, next, depth+1, ignores)
			}
		}
	}
	visit(root, "", 0, nil)
	wg.Wait()
	slices.SortFunc(found, func(a, b foundRepo) int { return strings.Compare(a.relative, b.relative) })
	return found
}

// enclosingRepo returns the work tree dir lies in, "" when there is none.
func enclosingRepo(ctx context.Context, gitBin, dir string) string {
	if noEnclosingRepo(dir) {
		return ""
	}
	out, err := runGit(ctx, gitBin, dir, "rev-parse", "--show-toplevel")
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		return ""
	}
	return filepath.Clean(strings.TrimSpace(string(out)))
}

// noEnclosingRepo spares starting git for a folder that is plainly not part of a repository. Once a link is involved,
// the parents git looks at are not the ones in the path, and only git can tell.
func noEnclosingRepo(dir string) bool {
	for {
		if st, err := os.Lstat(dir); err != nil || !st.IsDir() || fileOrDirExists(filepath.Join(dir, ".git")) {
			return false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return true
		}
		dir = parent
	}
}

// scanFolders lists the repositories in each folder, and the names of the folders without any. It always reads the disk:
// telling whether a remembered result still holds means checking every folder again, which takes longer than scanning.
func scanFolders(ctx context.Context, gitBin string, folders []*gitv1.GitFolderInput) (repos []*gitv1.GitRepoItem, plainFolders []string) {
	workers := make(chan struct{}, maxScanWorkers)
	perFolder := make([][]foundRepo, len(folders))
	labels := make([]string, len(folders))
	var wg sync.WaitGroup
	for i, folder := range folders {
		root, err := filepath.Abs(strings.TrimSpace(folder.Path))
		if labels[i] = folder.Name; labels[i] == "" {
			labels[i] = filepath.Base(root)
		}
		if err != nil {
			continue
		}
		wg.Go(func() {
			if st, err := os.Stat(root); err != nil || !st.IsDir() {
				return
			}
			perFolder[i] = walkRepos(ctx, root, workers)
			if len(perFolder[i]) == 0 {
				if top := enclosingRepo(ctx, gitBin, root); top != "" {
					perFolder[i] = []foundRepo{{path: top}}
				}
			}
		})
	}
	wg.Wait()

	seen := make(map[string]bool)
	for i, found := range perFolder {
		if len(found) == 0 {
			if labels[i] != "" {
				plainFolders = append(plainFolders, labels[i])
			}
			continue
		}
		for _, repo := range found {
			id := makeRepoID(repo.path)
			if seen[id] || len(repos) >= maxScanRepos {
				continue
			}
			seen[id] = true
			item := &gitv1.GitRepoItem{
				Id:       id,
				Name:     filepath.Base(repo.path),
				Path:     repo.path,
				Folder:   labels[i],
				Relative: repo.relative,
				Remote:   readOriginRemoteFast(ctx, gitBin, repo.path),
			}
			if repo.relative == "" {
				item.WorkspaceRoot = folders[i].WorkspaceRootId
			}
			repos = append(repos, item)
		}
	}
	return repos, plainFolders
}
