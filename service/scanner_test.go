package service_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"vantaloom.dev/plugins/git-repos/service"
	gitv1 "vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1"
	"vantaloom.dev/sdk/go/proc"
)

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func scan(t *testing.T, h *service.Handler, folders ...string) *gitv1.ScanGitReposResponse {
	t.Helper()
	req := &gitv1.ScanGitReposRequest{}
	for i, f := range folders {
		req.Folders = append(req.Folders, &gitv1.GitFolderInput{WorkspaceRootId: fmt.Sprint("ws-", i), Name: filepath.Base(f), Path: f})
	}
	res, err := h.ScanGitRepos(context.Background(), connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg
}

// 磁盘上的变化在下一次扫描就要看到，不需要强制重扫。被扫描文件夹自身的修改时间保持不变：
// 3.0.x 和 3.1.x 按这个时间判断缓存是否有效，看不到更深一层的变化。
func TestScanSeesEveryChangeAtOnce(t *testing.T) {
	root := filepath.Join(t.TempDir(), "work")
	nested := filepath.Join(root, "a", "b", "c")
	mustWrite(t, filepath.Join(nested, "x.txt"), "x")
	h := service.NewHandler("")
	expect := func(step string, want ...string) {
		t.Helper()
		var got []string
		for _, r := range scan(t, h, root).Repos {
			got = append(got, r.Relative+"|"+r.GetRemote().GetSlug())
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: got %q, want %q", step, got, want)
		}
	}
	keepingRootTime := func(change func()) {
		t.Helper()
		before, err := os.Stat(root)
		if err != nil {
			t.Fatal(err)
		}
		change()
		if err := os.Chtimes(root, before.ModTime(), before.ModTime()); err != nil {
			t.Fatal(err)
		}
	}

	expect("no repository")
	keepingRootTime(func() { gitExec(t, nested, "init") })
	expect("repository three levels down", "a/b/c|")
	gitExec(t, nested, "remote", "add", "origin", "git@github.com:foo/one.git")
	expect("remote added", "a/b/c|foo/one")
	gitExec(t, nested, "remote", "set-url", "origin", "git@github.com:foo/two.git")
	expect("remote changed", "a/b/c|foo/two")
	keepingRootTime(func() { gitExec(t, root, "init") })
	expect("folder became a repository", "|", "a/b/c|foo/two")
	keepingRootTime(func() { mustWrite(t, filepath.Join(root, ".gitignore"), "/a/\n") })
	expect("nested one ignored", "|")
	mustWrite(t, filepath.Join(root, ".gitignore"), "/z/\n")
	expect("no longer ignored", "|", "a/b/c|foo/two")
	if err := os.RemoveAll(filepath.Join(nested, ".git")); err != nil {
		t.Fatal(err)
	}
	expect("nested one removed", "|")

	if err := os.Rename(root, root+"-moved"); err != nil {
		t.Fatal(err)
	}
	if res := scan(t, h, root); len(res.Repos) != 0 || !slices.Equal(res.PlainFolders, []string{"work"}) {
		t.Fatalf("folder gone: %v", res)
	}
}

// 工作区文件夹位于某个仓库内部时显示外层仓库，外层仓库出现或消失也立即反映。
func TestScanFolderInsideARepository(t *testing.T) {
	outer := filepath.Join(t.TempDir(), "outer")
	inner := filepath.Join(outer, "src", "deep")
	mustWrite(t, filepath.Join(inner, "x.txt"), "x")
	h := service.NewHandler("")
	if res := scan(t, h, inner); len(res.Repos) != 0 {
		t.Fatalf("before: %v", res.Repos)
	}
	gitExec(t, outer, "init")
	gitExec(t, outer, "remote", "add", "origin", "https://gitlab.com/foo/outer.git")
	res := scan(t, h, inner)
	if len(res.Repos) != 1 || res.Repos[0].Name != "outer" || res.Repos[0].WorkspaceRoot != "ws-0" || res.Repos[0].GetRemote().GetHost() != "GitLab" {
		t.Fatalf("inside: %v", res.Repos)
	}
	if err := os.RemoveAll(filepath.Join(outer, ".git")); err != nil {
		t.Fatal(err)
	}
	if res := scan(t, h, inner); len(res.Repos) != 0 {
		t.Fatalf("after: %v", res.Repos)
	}
}

// 关联工作树的远端写在主仓库的配置里。
func TestScanWorktreeRemote(t *testing.T) {
	base := t.TempDir()
	main, linked := filepath.Join(base, "main"), filepath.Join(base, "linked")
	mustWrite(t, filepath.Join(main, "x.txt"), "x")
	gitExec(t, main, "init")
	gitExec(t, main, "add", ".")
	gitExec(t, main, "commit", "-m", "c1")
	gitExec(t, main, "worktree", "add", linked)
	h := service.NewHandler("")
	if res := scan(t, h, linked); len(res.Repos) != 1 || res.Repos[0].Remote != nil {
		t.Fatalf("no remote yet: %v", res.Repos)
	}
	gitExec(t, main, "remote", "add", "origin", "git@gitee.com:foo/bar.git")
	if res := scan(t, h, linked); res.Repos[0].GetRemote().GetSlug() != "foo/bar" {
		t.Fatalf("remote: %v", res.Repos)
	}
}

// 文件夹里的链接指向别处，不跟进去。直接把链接当作工作区文件夹时照常扫描。
func TestScanDoesNotFollowLinks(t *testing.T) {
	base := t.TempDir()
	root, elsewhere := filepath.Join(base, "root"), filepath.Join(base, "elsewhere")
	mustWrite(t, filepath.Join(elsewhere, "x.txt"), "x")
	gitExec(t, elsewhere, "init")
	mustWrite(t, filepath.Join(root, "y.txt"), "y")
	link := filepath.Join(root, "link")
	if runtime.GOOS == "windows" {
		mk, err := proc.Start(context.Background(), proc.Spec{Path: "cmd", Args: []string{"/c", "mklink", "/J", link, elsewhere}})
		if err != nil {
			t.Fatal(err)
		}
		if err := mk.Wait(); err != nil {
			t.Fatalf("mklink /J: %v", err)
		}
	} else if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}
	h := service.NewHandler("")
	if res := scan(t, h, root); len(res.Repos) != 0 {
		t.Fatalf("followed the link: %v", res.Repos)
	}
	if res := scan(t, h, link); len(res.Repos) != 1 {
		t.Fatalf("link as workspace folder: %v", res)
	}
}

// 最多列 64 个仓库，按文件夹顺序和路径取，每次相同。因此没列出来的文件夹不能说成没有仓库。
func TestScanLimitIsStable(t *testing.T) {
	base := t.TempDir()
	first, second := filepath.Join(base, "first"), filepath.Join(base, "second")
	for i := range 70 {
		mustWrite(t, filepath.Join(first, fmt.Sprintf("r%02d", i), ".git", "config"), "")
	}
	mustWrite(t, filepath.Join(second, "one", ".git", "config"), "")
	res := scan(t, service.NewHandler(""), first, second)
	if len(res.Repos) != 64 || res.Repos[0].Relative != "r00" || res.Repos[63].Relative != "r63" || len(res.PlainFolders) != 0 {
		t.Fatalf("%d repos, plain %v", len(res.Repos), res.PlainFolders)
	}
}

func TestInterruptedScanIsAnError(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "r", ".git", "config"), "")
	h := service.NewHandler("")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := &gitv1.ScanGitReposRequest{Folders: []*gitv1.GitFolderInput{{Path: root}}}
	if res, err := h.ScanGitRepos(ctx, connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("want Canceled, got %v %v", res, err)
	}
	if res := scan(t, h, root); len(res.Repos) != 1 {
		t.Fatalf("the next scan: %v", res)
	}
}

func TestDiffPathsStayInTheRepository(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	mustWrite(t, filepath.Join(repo, "sub", "a.txt"), "one\n")
	mustWrite(t, filepath.Join(base, "outside.txt"), "secret\n")
	gitExec(t, repo, "init")
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "c1")
	mustWrite(t, filepath.Join(repo, "sub", "a.txt"), "two\n")
	h := service.NewHandler("")
	id := scan(t, h, repo).Repos[0].Id

	outside := []string{"", "..", "../outside.txt", "sub/../../outside.txt", repo, filepath.Join(base, "outside.txt"), repo + "-other/a.txt"}
	if runtime.GOOS == "windows" {
		outside = append(outside, "C:/Windows/win.ini", `C:\Windows\win.ini`, "C:outside.txt", `Q:\x.txt`, `\\server\share\x.txt`)
	} else {
		outside = append(outside, "/etc/passwd")
	}
	ctx := context.Background()
	for _, p := range outside {
		if _, err := h.GetGitWorkingDiff(ctx, connect.NewRequest(&gitv1.GetGitWorkingDiffRequest{RepoId: id, Path: p})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("working diff of %q: want PermissionDenied, got %v", p, err)
		}
		if _, err := h.GetGitCommitDiff(ctx, connect.NewRequest(&gitv1.GetGitCommitDiffRequest{RepoId: id, Hash: "HEAD", Path: p})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("commit diff of %q: want PermissionDenied, got %v", p, err)
		}
	}
	for _, p := range []string{"sub/a.txt", `sub\a.txt`, filepath.Join(repo, "sub", "a.txt")} {
		res, err := h.GetGitWorkingDiff(ctx, connect.NewRequest(&gitv1.GetGitWorkingDiffRequest{RepoId: id, Path: p}))
		if err != nil || !strings.Contains(res.Msg.GetDiff(), "-one\n+two\n") {
			t.Errorf("working diff of %q: %v %v", p, res, err)
		}
	}
}
