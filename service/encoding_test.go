package service_test

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"vantaloom.dev/plugins/git-repos/service"
	gitv1 "vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1"
	"vantaloom.dev/sdk/go/proc"
)

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	mp, err := proc.Start(context.Background(), proc.Spec{Path: "git", Args: args, Dir: dir, Stdout: &out})
	if err == nil {
		err = mp.Wait()
	}
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(out.String())
}

// GBK 源文件和提交说明不是合法 UTF-8。请求仍要成功，认不出的字节显示为替代字符。
func TestContentThatIsNotUTF8(t *testing.T) {
	const gbk = "\xc4\xe3\xba\xc3"
	repo := filepath.Join(t.TempDir(), "repo")
	mustWrite(t, filepath.Join(repo, "a.c"), "// "+gbk+"\nint a;\n")
	gitExec(t, repo, "init")
	gitExec(t, repo, "add", "a.c")
	gitExec(t, repo, "commit", "-m", "c1")
	// `git commit` 会转换提交说明，这里直接写入提交对象，与其他工具留下的旧提交一样。
	object := filepath.Join(repo, ".git", "raw-commit")
	mustWrite(t, object, "tree "+gitOutput(t, repo, "rev-parse", "HEAD^{tree}")+
		"\nauthor "+gbk+" <a@b.c> 1700000000 +0000\ncommitter x <a@b.c> 1700000000 +0000\n\nsubject "+gbk+"\n\nbody "+gbk+"\n")
	gitExec(t, repo, "update-ref", "HEAD", gitOutput(t, repo, "hash-object", "-t", "commit", "-w", object))
	mustWrite(t, filepath.Join(repo, "a.c"), "// "+gbk+gbk+"\nint a;\n")
	mustWrite(t, filepath.Join(repo, "new.c"), "// "+gbk+"\n")

	h := service.NewHandler("")
	ctx := context.Background()
	id := scan(t, h, repo).Repos[0].Id
	sendable := func(what string, m proto.Message, err error, want string, got string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if _, err := proto.Marshal(m); err != nil {
			t.Errorf("%s cannot be sent: %v", what, err)
		}
		if !strings.Contains(got, want) {
			t.Errorf("%s: %q lacks %q", what, got, want)
		}
	}
	// 每个字节各占一个替代字符，改动前后长度不同的两行才不会显示成一样。
	bad := strings.Repeat("\uFFFD", 4)
	for name, want := range map[string]string{"a.c": "-// " + bad + "\n+// " + bad + bad + "\n", "new.c": "+// " + bad + "\n"} {
		res, err := h.GetGitWorkingDiff(ctx, connect.NewRequest(&gitv1.GetGitWorkingDiffRequest{RepoId: id, Path: name}))
		sendable("working diff of "+name, res.Msg, err, want, res.Msg.GetDiff())
	}
	diff, err := h.GetGitCommitDiff(ctx, connect.NewRequest(&gitv1.GetGitCommitDiffRequest{RepoId: id, Hash: "HEAD", Path: "a.c"}))
	sendable("commit diff", diff.Msg, err, "int a;", diff.Msg.GetDiff())
	log, err := h.ListGitCommits(ctx, connect.NewRequest(&gitv1.ListGitCommitsRequest{RepoId: id}))
	sendable("log", log.Msg, err, "subject \uFFFD", log.Msg.GetCommits()[0].GetSubject())
	detail, err := h.GetGitCommit(ctx, connect.NewRequest(&gitv1.GetGitCommitRequest{RepoId: id, Hash: "HEAD"}))
	sendable("commit", detail.Msg, err, "body \uFFFD", detail.Msg.GetCommit().GetBody())
}
