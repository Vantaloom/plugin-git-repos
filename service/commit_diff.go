package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	gitv1 "vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1"
	"vantaloom.dev/sdk/go/arena"
)

var (
	ErrRepoNotFound = errors.New("git-repos: repository not registered")
	ErrInvalidRef   = errors.New("git-repos: invalid or unsafe git revision")
	ErrPathEscape   = errors.New("git-repos: file path escapes repository root")
)

func isSafeRef(ref string) bool {
	if len(ref) == 0 || len(ref) > 128 || strings.HasPrefix(ref, "-") {
		return false
	}
	for i := 0; i < len(ref); i++ {
		ch := ref[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') ||
			ch == '_' || ch == '-' || ch == '/' || ch == '.' || ch == '~' || ch == '^' {
			continue
		}
		return false
	}
	return true
}

// cleanRepoRelPath turns the path a client asks for into a slash path relative to the repository. An absolute path is
// accepted when it lies inside the repository.
func cleanRepoRelPath(repoAbs, path string) (string, error) {
	if strings.IndexByte(path, 0) >= 0 {
		return "", ErrPathEscape
	}
	if filepath.IsAbs(path) || filepath.VolumeName(path) != "" {
		rel, err := filepath.Rel(repoAbs, path)
		if err != nil {
			return "", ErrPathEscape
		}
		path = rel // `..` when it lies outside
	}
	slash := strings.Trim(strings.ReplaceAll(path, `\`, "/"), "/")
	for _, seg := range strings.Split(slash, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", ErrPathEscape
		}
	}
	return slash, nil
}

func applyNumstatItems(raw []byte, dst map[string]*gitv1.GitFileChangeItem) {
	tokens := bytes.Split(raw, []byte{0})
	for i := 0; i < len(tokens); i++ {
		tok := string(tokens[i])
		if tok == "" {
			continue
		}
		parts := strings.SplitN(tok, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		isBin := parts[0] == "-" || parts[1] == "-"
		adds, _ := strconv.ParseUint(parts[0], 10, 32)
		dels, _ := strconv.ParseUint(parts[1], 10, 32)
		p := parts[2]
		if p == "" && i+2 < len(tokens) {
			p = strings.ReplaceAll(string(tokens[i+2]), `\`, "/")
			i += 2
		} else {
			p = strings.ReplaceAll(p, `\`, "/")
		}
		if existing, ok := dst[p]; ok {
			existing.Additions = uint32(adds)
			existing.Deletions = uint32(dels)
			existing.Binary = isBin
		}
	}
}

func isMissingRevisionErr(err error) bool {
	var gErr *gitExecError
	if !errors.As(err, &gErr) {
		return false
	}
	low := strings.ToLower(gErr.stderr)
	if strings.Contains(low, "not a git repository") {
		return false
	}
	return strings.Contains(low, "unknown revision") ||
		strings.Contains(low, "bad revision") ||
		strings.Contains(low, "bad object") ||
		strings.Contains(low, "invalid object name")
}

func repoHasHead(ctx context.Context, gitBin, repoPath string) (bool, error) {
	if _, err := runGit(ctx, gitBin, repoPath, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		return true, nil
	}
	// Verify repo itself is healthy (e.g. unborn branch on a valid repo).
	if _, stErr := runGit(ctx, gitBin, repoPath, "status", "--porcelain=v1"); stErr != nil {
		return false, stErr
	}
	return false, nil
}

func (h *Handler) GetGitCommit(ctx context.Context, req *connect.Request[gitv1.GetGitCommitRequest]) (*connect.Response[gitv1.GetGitCommitResponse], error) {
	tr, err := h.getRepo(req.Msg.RepoId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	hash := strings.TrimSpace(req.Msg.Hash)
	if !isSafeRef(hash) {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrInvalidRef)
	}

	repoPath := tr.repoPath()
	var commitItem *gitv1.GitCommitItem
	ca, cErr := h.ensureCommitArena(ctx, tr)
	if cErr != nil {
		return nil, connect.NewError(gitConnectCode(cErr), cErr)
	}
	if found, ok := ca.FindByHash(hash); ok {
		commitItem = found
	}

	if commitItem == nil {
		raw, gErr := runGit(ctx, h.gitBin, repoPath, "show", "-s", "-z", "--format="+GitLogFormatZ, hash)
		if gErr != nil {
			if isMissingRevisionErr(gErr) {
				return connect.NewResponse(&gitv1.GetGitCommitResponse{Exists: false}), nil
			}
			return nil, connect.NewError(gitConnectCode(gErr), gErr)
		}
		tmpArena, pErr := StreamParseGitLogToArena(bytes.NewReader(raw), "", 1)
		if pErr != nil {
			return nil, connect.NewError(connect.CodeInternal, pErr)
		}
		if tmpArena.Len() == 0 {
			return connect.NewResponse(&gitv1.GetGitCommitResponse{Exists: false}), nil
		}
		commitItem = tmpArena.MaterializeRange(0, 1)[0]
	}

	// Collect changed files in commit (`--root` handles initial commit cleanly!)
	byPath := make(map[string]*gitv1.GitFileChangeItem)
	nsOut, nsErr := runGit(ctx, h.gitBin, repoPath, "diff-tree", "--root", "--no-commit-id", "--name-status", "-r", "-M", "-z", hash)
	if nsErr != nil {
		return nil, connect.NewError(gitConnectCode(nsErr), nsErr)
	}
	tokens := bytes.Split(nsOut, []byte{0})
	for i := 0; i < len(tokens); i++ {
		code := string(tokens[i])
		if code == "" || i+1 >= len(tokens) {
			continue
		}
		switch code[0] {
		case 'R', 'C':
			if i+2 >= len(tokens) {
				break
			}
			oldP := strings.ReplaceAll(string(tokens[i+1]), `\`, "/")
			newP := strings.ReplaceAll(string(tokens[i+2]), `\`, "/")
			i += 2
			byPath[newP] = &gitv1.GitFileChangeItem{Path: newP, Status: gitv1.GitChangeKind_GIT_CHANGE_KIND_RENAMED, OldPath: oldP}
		case 'A':
			p := strings.ReplaceAll(string(tokens[i+1]), `\`, "/")
			i++
			byPath[p] = &gitv1.GitFileChangeItem{Path: p, Status: gitv1.GitChangeKind_GIT_CHANGE_KIND_ADDED}
		case 'D':
			p := strings.ReplaceAll(string(tokens[i+1]), `\`, "/")
			i++
			byPath[p] = &gitv1.GitFileChangeItem{Path: p, Status: gitv1.GitChangeKind_GIT_CHANGE_KIND_DELETED}
		default:
			p := strings.ReplaceAll(string(tokens[i+1]), `\`, "/")
			i++
			byPath[p] = &gitv1.GitFileChangeItem{Path: p, Status: gitv1.GitChangeKind_GIT_CHANGE_KIND_MODIFIED}
		}
	}

	numOut, nErr := runGit(ctx, h.gitBin, repoPath, "diff-tree", "--root", "--no-commit-id", "--numstat", "-r", "-M", "-z", hash)
	if nErr != nil {
		return nil, connect.NewError(gitConnectCode(nErr), nErr)
	}
	applyNumstatItems(numOut, byPath)

	files := make([]*gitv1.GitFileChangeItem, 0, len(byPath))
	for _, f := range byPath {
		files = append(files, f)
	}
	slices.SortFunc(files, func(a, b *gitv1.GitFileChangeItem) int { return strings.Compare(a.Path, b.Path) })

	return connect.NewResponse(&gitv1.GetGitCommitResponse{
		Exists: true,
		Commit: commitItem,
		Files:  files,
	}), nil
}

func (h *Handler) GetGitCommitDiff(ctx context.Context, req *connect.Request[gitv1.GetGitCommitDiffRequest]) (*connect.Response[gitv1.GetGitCommitDiffResponse], error) {
	tr, err := h.getRepo(req.Msg.RepoId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	hash := strings.TrimSpace(req.Msg.Hash)
	if !isSafeRef(hash) {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrInvalidRef)
	}
	repoPath := tr.repoPath()
	cleanRel, err := cleanRepoRelPath(repoPath, req.Msg.Path)
	if err != nil {
		return nil, connect.NewError(connect.CodePermissionDenied, err)
	}

	out, err := runGit(ctx, h.gitBin, repoPath, "show", "--root", "--format=", hash, "--", cleanRel)
	if err != nil {
		return nil, connect.NewError(gitConnectCode(err), err)
	}
	if len(out) == 0 {
		return connect.NewResponse(&gitv1.GetGitCommitDiffResponse{Exists: false}), nil
	}
	if bytes.Contains(out, []byte("\nBinary files ")) || strings.HasPrefix(string(out), "Binary files ") {
		return connect.NewResponse(&gitv1.GetGitCommitDiffResponse{Exists: true, Binary: true}), nil
	}
	const maxDiffBytes = 2 << 20
	if len(out) > maxDiffBytes {
		return connect.NewResponse(&gitv1.GetGitCommitDiffResponse{Exists: true, Binary: true}), nil
	}
	norm, _ := arena.NormalizeLF(string(out))
	return connect.NewResponse(&gitv1.GetGitCommitDiffResponse{
		Exists: true,
		Binary: false,
		Diff:   norm,
	}), nil
}

func (h *Handler) GetGitWorkingDiff(ctx context.Context, req *connect.Request[gitv1.GetGitWorkingDiffRequest]) (*connect.Response[gitv1.GetGitWorkingDiffResponse], error) {
	tr, err := h.getRepo(req.Msg.RepoId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	repoPath := tr.repoPath()
	cleanRel, err := cleanRepoRelPath(repoPath, req.Msg.Path)
	if err != nil {
		return nil, connect.NewError(connect.CodePermissionDenied, err)
	}

	hasHead, headErr := repoHasHead(ctx, h.gitBin, repoPath)
	if headErr != nil {
		return nil, connect.NewError(gitConnectCode(headErr), headErr)
	}

	if hasHead {
		out, dErr := runGit(ctx, h.gitBin, repoPath, "diff", "HEAD", "--", cleanRel)
		if dErr != nil {
			return nil, connect.NewError(gitConnectCode(dErr), dErr)
		}
		if len(out) > 0 {
			if bytes.Contains(out, []byte("\nBinary files ")) || strings.HasPrefix(string(out), "Binary files ") {
				return connect.NewResponse(&gitv1.GetGitWorkingDiffResponse{Exists: true, Binary: true}), nil
			}
			const maxDiffBytes = 2 << 20
			if len(out) > maxDiffBytes {
				return connect.NewResponse(&gitv1.GetGitWorkingDiffResponse{Exists: true, Binary: true}), nil
			}
			norm, _ := arena.NormalizeLF(string(out))
			return connect.NewResponse(&gitv1.GetGitWorkingDiffResponse{
				Exists: true,
				Binary: false,
				Diff:   norm,
			}), nil
		}
	}

	// Untracked (or staged-new in unborn repo) file fallback
	porcelain, pErr := runGit(ctx, h.gitBin, repoPath, "status", "--porcelain=v1", "--", cleanRel)
	if pErr != nil {
		return nil, connect.NewError(gitConnectCode(pErr), pErr)
	}
	if !strings.HasPrefix(string(porcelain), "?? ") && !(!hasHead && strings.HasPrefix(string(porcelain), "A  ")) {
		return connect.NewResponse(&gitv1.GetGitWorkingDiffResponse{Exists: false}), nil
	}

	absFile := filepath.Join(repoPath, filepath.FromSlash(cleanRel))
	if lstat, lErr := os.Lstat(absFile); lErr != nil {
		if errors.Is(lErr, os.ErrNotExist) {
			return connect.NewResponse(&gitv1.GetGitWorkingDiffResponse{Exists: false}), nil
		}
		return nil, connect.NewError(gitConnectCode(lErr), lErr)
	} else if lstat.Mode()&os.ModeSymlink != 0 {
		// Reject symlinks on untracked working-diff reads so symlinks never exfiltrate outside repoPath.
		return nil, connect.NewError(connect.CodePermissionDenied, ErrPathEscape)
	} else if lstat.Size() > 2<<20 {
		return connect.NewResponse(&gitv1.GetGitWorkingDiffResponse{Exists: true, Binary: true}), nil
	}
	if realRepo, e1 := filepath.EvalSymlinks(repoPath); e1 == nil {
		realFile, e2 := filepath.EvalSymlinks(absFile)
		if e2 != nil {
			return nil, connect.NewError(connect.CodePermissionDenied, ErrPathEscape)
		}
		relReal, e3 := filepath.Rel(realRepo, realFile)
		if e3 != nil || relReal == ".." || strings.HasPrefix(relReal, ".."+string(filepath.Separator)) || filepath.IsAbs(relReal) {
			return nil, connect.NewError(connect.CodePermissionDenied, ErrPathEscape)
		}
	}
	data, rErr := os.ReadFile(absFile)
	if rErr != nil {
		if errors.Is(rErr, os.ErrNotExist) {
			return connect.NewResponse(&gitv1.GetGitWorkingDiffResponse{Exists: false}), nil
		}
		return nil, connect.NewError(gitConnectCode(rErr), rErr)
	}
	if bytes.IndexByte(data[:min(len(data), 8192)], 0) >= 0 {
		return connect.NewResponse(&gitv1.GetGitWorkingDiffResponse{Exists: true, Binary: true}), nil
	}
	norm, lineCount := arena.NormalizeLF(string(validUTF8(data)))
	var b strings.Builder
	b.WriteString("--- /dev/null\n+++ b/" + cleanRel + "\n@@ -0,0 +1," + strconv.FormatUint(uint64(lineCount), 10) + " @@\n")
	for _, ln := range strings.Split(strings.TrimSuffix(norm, "\n"), "\n") {
		if norm == "" {
			break
		}
		b.WriteByte('+')
		b.WriteString(ln)
		b.WriteByte('\n')
	}
	return connect.NewResponse(&gitv1.GetGitWorkingDiffResponse{
		Exists: true,
		Binary: false,
		Diff:   b.String(),
	}), nil
}

func splitNonEmptyLines(raw []byte) []string {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil
	}
	parts := strings.Split(text, "\n")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func collectWorkingChanges(ctx context.Context, gitBin, repoPath string, hasHead bool) ([]*gitv1.GitFileChangeItem, error) {
	stOut, err := runGit(ctx, gitBin, repoPath, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, err
	}
	if len(stOut) == 0 {
		return nil, nil
	}
	byPath := make(map[string]*gitv1.GitFileChangeItem)
	tokens := bytes.Split(stOut, []byte{0})
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) < 4 {
			continue
		}
		xy, p := string(tok[:2]), strings.ReplaceAll(string(tok[3:]), `\`, "/")
		var oldP string
		kind := gitv1.GitChangeKind_GIT_CHANGE_KIND_MODIFIED
		switch {
		case xy == "??" || strings.ContainsRune(xy, 'A'):
			kind = gitv1.GitChangeKind_GIT_CHANGE_KIND_ADDED
		case strings.ContainsRune(xy, 'D'):
			kind = gitv1.GitChangeKind_GIT_CHANGE_KIND_DELETED
		case strings.ContainsRune(xy, 'R'):
			kind = gitv1.GitChangeKind_GIT_CHANGE_KIND_RENAMED
			if i+1 < len(tokens) {
				oldP = strings.ReplaceAll(string(tokens[i+1]), `\`, "/")
				i++
			}
		}
		item := &gitv1.GitFileChangeItem{Path: p, Status: kind, OldPath: oldP}
		if xy == "??" {
			if data, rErr := os.ReadFile(filepath.Join(repoPath, filepath.FromSlash(p))); rErr == nil && len(data) <= 256*1024 {
				if bytes.IndexByte(data[:min(len(data), 8192)], 0) >= 0 {
					item.Binary = true
				} else {
					_, lines := arena.NormalizeLFBytes(data)
					item.Additions = lines
				}
			}
		}
		byPath[p] = item
	}
	if hasHead {
		numOut, nErr := runGit(ctx, gitBin, repoPath, "diff", "--numstat", "-z", "HEAD")
		if nErr != nil {
			return nil, nErr
		}
		applyNumstatItems(numOut, byPath)
	}
	out := make([]*gitv1.GitFileChangeItem, 0, len(byPath))
	for _, v := range byPath {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b *gitv1.GitFileChangeItem) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

func fileOrDirExists(p string) bool { _, err := os.Lstat(p); return err == nil }

func detectOngoingOperation(ctx context.Context, gitBin, repoPath, gitDir string) (*gitv1.GitOperationInfo, error) {
	var kind gitv1.GitOperationKind
	switch {
	case fileOrDirExists(filepath.Join(gitDir, "rebase-merge")) || fileOrDirExists(filepath.Join(gitDir, "rebase-apply")):
		kind = gitv1.GitOperationKind_GIT_OPERATION_KIND_REBASE
	case fileOrDirExists(filepath.Join(gitDir, "MERGE_HEAD")):
		kind = gitv1.GitOperationKind_GIT_OPERATION_KIND_MERGE
	case fileOrDirExists(filepath.Join(gitDir, "CHERRY_PICK_HEAD")):
		kind = gitv1.GitOperationKind_GIT_OPERATION_KIND_CHERRY_PICK
	case fileOrDirExists(filepath.Join(gitDir, "REVERT_HEAD")):
		kind = gitv1.GitOperationKind_GIT_OPERATION_KIND_REVERT
	default:
		return nil, nil
	}
	out, err := runGit(ctx, gitBin, repoPath, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil, err
	}
	var conflicts []string
	for _, tok := range bytes.Split(out, []byte{0}) {
		if len(tok) > 0 {
			conflicts = append(conflicts, strings.ReplaceAll(string(tok), `\`, "/"))
		}
	}
	return &gitv1.GitOperationInfo{Kind: kind, Conflicts: conflicts}, nil
}
