package gitexport_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/szymonrychu/any-skills/internal/config"
	"github.com/szymonrychu/any-skills/internal/engine"
	"github.com/szymonrychu/any-skills/internal/gitexport"
	"github.com/szymonrychu/any-skills/internal/skills"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// run is git on a throwaway repository, without the machine's own config and hooks.
func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

func gitEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com"}
}

// newKey is a fresh key pair, the private half also as a file.
func newKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(file, pem.EncodeToMemory(must(ssh.MarshalPrivateKey(priv, ""))), 0o600); err != nil {
		t.Fatal(err)
	}
	return must(ssh.NewSignerFromKey(priv)), file
}

type fixture struct {
	t     *testing.T
	e     *engine.Engine
	p     skills.Principal // who publishes and deletes
	repo  string           // the bare repository behind the SSH server
	x     *gitexport.Exporter
	log   bytes.Buffer
	down  atomic.Bool  // the server refuses pushes
	conns atomic.Int32 // made to the server
}

// counted counts the files the export reads.
type counted struct {
	*engine.Engine
	files int
}

func (c *counted) GetFile(ctx context.Context, p skills.Principal, name, path string, version int) (skills.File, error) {
	c.files++
	return c.Engine.GetFile(ctx, p, name, path, version)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, repo: t.TempDir()}
	run(t, f.repo, "init", "--bare", "-b", "main")
	cfg := config.Default()
	cfg.Database = config.Database{Driver: "sqlite", URL: "file:" + filepath.Join(t.TempDir(), "skills.db")}
	f.e = must(engine.New(t.Context(), &cfg, ""))
	t.Cleanup(func() { _ = f.e.Close() })
	f.p = f.e.LocalPrincipal()
	must(f.e.CreateCategory(t.Context(), f.p, "tools"))
	host, _ := newKey(t)
	client, keyFile := newKey(t)
	f.x = &gitexport.Exporter{Engine: f.e, Log: slog.New(slog.NewTextHandler(&f.log, nil)), Remote: gitexport.Remote{ExportGit: config.ExportGit{
		URL: "ssh://git@" + f.serve(host, client.PublicKey()) + "/skills.git", Branch: "main", KeyFile: keyFile,
		HostKey: string(ssh.MarshalAuthorizedKey(host.PublicKey()))}}}
	return f
}

// serve runs an SSH server that takes one key and offers git on the repository.
func (f *fixture) serve(host ssh.Signer, client ssh.PublicKey) string {
	conf := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if !bytes.Equal(k.Marshal(), client.Marshal()) {
			return nil, io.EOF
		}
		return nil, nil
	}}
	conf.AddHostKey(host)
	ln := must(net.Listen("tcp", "127.0.0.1:0"))
	f.t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.session(c, conf)
		}
	}()
	return ln.Addr().String()
}

func (f *fixture) session(c net.Conn, conf *ssh.ServerConfig) {
	defer func() { _ = c.Close() }()
	f.conns.Add(1)
	_, chans, reqs, err := ssh.NewServerConn(c, conf)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, creqs, err := nc.Accept()
		if err != nil {
			return
		}
		for r := range creqs {
			_ = r.Reply(r.Type == "exec", nil)
			if r.Type != "exec" {
				continue
			}
			service, _, _ := strings.Cut(string(r.Payload[4:]), " ")
			status := uint32(1)
			if service == "git-upload-pack" || service == "git-receive-pack" && !f.down.Load() {
				cmd := exec.Command("git", strings.TrimPrefix(service, "git-"), f.repo)
				cmd.Env, cmd.Stdin, cmd.Stdout = gitEnv(), ch, ch
				if cmd.Run() == nil {
					status = 0
				}
			}
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ S uint32 }{status}))
			_ = ch.Close()
		}
	}
}

func (f *fixture) publish(name, text string, files ...string) {
	f.t.Helper()
	ctx, p := f.t.Context(), f.p
	if _, err := f.e.GetDraft(ctx, p, name); err != nil {
		must(f.e.CreateSkill(ctx, p, skills.SkillInput{Name: name, Description: "About " + name, Category: "tools", Markdown: "# " + name + "\n"}))
	}
	for _, path := range append(files, "docs/extra.txt") {
		must(f.e.PutFile(ctx, p, name, skills.FileInput{Path: path, Content: []byte(text), DraftRev: must(f.e.GetDraft(ctx, p, name)).DraftRev}))
	}
	must(f.e.Publish(ctx, p, name, skills.PublishInput{DraftRev: must(f.e.GetDraft(ctx, p, name)).DraftRev}))
}

func (f *fixture) remove(name string) {
	f.t.Helper()
	ctx, p := f.t.Context(), f.p
	if err := f.e.DeleteSkill(ctx, p, name, must(f.e.GetDraft(ctx, p, name)).Rev); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) pass() {
	f.t.Helper()
	if err := f.x.Pass(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

// files lists the paths on the branch.
func (f *fixture) files() string {
	return strings.Join(strings.Fields(run(f.t, f.repo, "ls-tree", "-r", "--name-only", "main")), " ")
}

func (f *fixture) commits() string {
	return strings.TrimSpace(run(f.t, f.repo, "rev-list", "--count", "main"))
}

func (f *fixture) metrics() string {
	w := httptest.NewRecorder()
	f.x.ServeHTTP(w, nil)
	return w.Body.String()
}

func (f *fixture) backlog(n string) {
	f.t.Helper()
	if m := f.metrics(); !strings.Contains(m, "\nany_skills_git_export_backlog_skills "+n+"\n") {
		f.t.Fatalf("want a backlog of %s: %s", n, m)
	}
}

func TestPublishChangeAndDeleteReachTheRepository(t *testing.T) {
	f := newFixture(t)
	f.publish("a", "one")
	f.publish("b", "bee")
	f.pass()
	if got := f.files(); got != ".any-skills-export default/a/SKILL.md default/a/docs/extra.txt default/b/SKILL.md default/b/docs/extra.txt" {
		t.Fatalf("files = %s", got)
	}
	if md := run(t, f.repo, "show", "main:default/a/SKILL.md"); !strings.Contains(md, "description: About a") || !strings.Contains(md, "# a\n") {
		t.Fatalf("SKILL.md = %q", md)
	}
	f.backlog("0")
	c := &counted{Engine: f.e}
	f.x.Engine = c
	conns := f.conns.Load()
	f.pass()
	if got := f.commits(); got != "1" || c.files != 0 || f.conns.Load() != conns {
		t.Fatalf("an idle pass: %s commits, %d files read, %d new connections", got, c.files, f.conns.Load()-conns)
	}

	f.publish("a", "two")
	f.pass()
	if got := run(t, f.repo, "show", "main:default/a/docs/extra.txt"); got != "two" || f.commits() != "2" {
		t.Fatalf("after the change: %q, %s commits", got, f.commits())
	}

	f.remove("a")
	f.pass()
	if got := f.files(); got != ".any-skills-export default/b/SKILL.md default/b/docs/extra.txt" {
		t.Fatalf("after the delete: %s", got)
	}

	// a restarted server knows nothing of the earlier passes and still removes what it made
	f.remove("b")
	f.x = &gitexport.Exporter{Engine: f.e, Remote: f.x.Remote, Log: f.x.Log}
	f.pass()
	if got := f.files(); got != ".any-skills-export" {
		t.Fatalf("after the last delete: %s", got)
	}
	run(t, f.repo, "fsck", "--strict")
}

func TestFailedPushIsRetriedAndPublishingGoesOn(t *testing.T) {
	f := newFixture(t)
	f.publish("a", "one")
	f.pass()
	f.down.Store(true)
	f.publish("a", "two")
	err := f.x.Pass(t.Context())
	if err == nil || !strings.Contains(err.Error(), "push was refused") {
		t.Fatalf("err = %v", err)
	}
	f.publish("b", "bee")
	if err := f.x.Pass(t.Context()); err == nil {
		t.Fatal("want an error while the server refuses pushes")
	}
	f.backlog("2")
	f.down.Store(false)
	f.pass()
	f.backlog("0")
	if got := run(t, f.repo, "show", "main:default/a/docs/extra.txt"); got != "two" || !strings.Contains(f.files(), "default/b/") {
		t.Fatalf("after the retry: %q, %s", got, f.files())
	}
}

func TestForeignFilesStay(t *testing.T) {
	f := newFixture(t)
	// people put a README, a link and folders beside the ones of the export
	work := t.TempDir()
	for _, p := range []string{"README.md", "default/notes.txt", "default/taken/SKILL.md"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(work, p)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, p), []byte("ours"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc", filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	run(t, work, "--git-dir="+f.repo, "--work-tree="+work, "add", "-A")
	run(t, work, "--git-dir="+f.repo, "--work-tree="+work, "commit", "-m", "ours")
	f.publish("a", "one")
	f.publish("taken", "mine")
	f.pass()
	f.backlog("1")

	// the conflict is known: an idle pass does not look again
	conns := f.conns.Load()
	f.pass()
	f.backlog("1")
	if got := f.conns.Load(); got != conns {
		t.Fatalf("an idle pass connected: %d, then %d", conns, got)
	}

	// a path that is not safe in git leaves the skill as the branch has it
	f.publish("a", "two", "hooks/.git/config")
	f.pass()
	f.backlog("2")
	if got := run(t, f.repo, "show", "main:default/a/docs/extra.txt"); got != "one" {
		t.Fatalf("a = %q", got)
	}
	if n := strings.Count(f.log.String(), "did not make"); n != 1 || !strings.Contains(f.log.String(), "default/taken") {
		t.Fatalf("the conflict was logged %d times: %s", n, f.log.String())
	}

	f.remove("a")
	f.remove("taken")
	f.pass()
	if got := f.files(); got != ".any-skills-export README.md default/notes.txt default/taken/SKILL.md link" {
		t.Fatalf("files = %s", got)
	}
	f.backlog("0")
}

func TestAnIdenticalFolderIsOursOnlyWithoutAList(t *testing.T) {
	cases := []struct {
		name    string
		list    func(path string) error // what happens to the list
		backlog string
		after   string // the branch once the skill is deleted
	}{
		{"the list is lost", os.Remove, "0", ".any-skills-export"},
		{"the list does not name it", func(path string) error { return os.WriteFile(path, nil, 0o600) }, "1",
			".any-skills-export default/a/SKILL.md default/a/docs/extra.txt"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.publish("a", "one")
			f.pass()
			work := t.TempDir()
			run(t, work, "clone", "-q", f.repo, ".")
			if err := c.list(filepath.Join(work, gitexport.Manifest)); err != nil {
				t.Fatal(err)
			}
			run(t, work, "commit", "-qam", "list")
			run(t, work, "push", "-q", f.repo, "main")
			f.x = &gitexport.Exporter{Engine: f.e, Remote: f.x.Remote, Log: f.x.Log}
			f.pass()
			f.backlog(c.backlog)
			f.remove("a")
			f.pass()
			if got := f.files(); got != c.after {
				t.Fatalf("files = %s", got)
			}
		})
	}
}

func TestEveryTenantHasItsFolder(t *testing.T) {
	f := newFixture(t)
	f.publish("a", "one")
	for _, tenant := range []skills.TenantID{"other", "aux"} {
		f.p.TenantID = tenant
		must(f.e.CreateCategory(t.Context(), f.p, "tools"))
		f.publish("a", string(tenant))
	}
	f.p.TenantID = "other"
	f.publish("nul", "two")
	f.pass()
	// Windows keeps aux and nul for devices, so neither becomes a folder
	f.backlog("2")
	if got := f.files(); got != ".any-skills-export default/a/SKILL.md default/a/docs/extra.txt other/a/SKILL.md other/a/docs/extra.txt" {
		t.Fatalf("files = %s", got)
	}
	if got := run(t, f.repo, "show", "main:other/a/docs/extra.txt"); got != "other" {
		t.Fatalf("other/a = %q", got)
	}
}

func TestPassesAtAHangingServerLeaveNothingBehind(t *testing.T) {
	f := newFixture(t)
	f.publish("a", "one")
	// the kernel takes the connections, nothing ever answers on them
	ln := must(net.Listen("tcp", "127.0.0.1:0"))
	t.Cleanup(func() { _ = ln.Close() })
	f.x.Remote.URL, f.x.Remote.Timeout = "ssh://git@"+ln.Addr().String()+"/skills.git", 200*time.Millisecond
	before := runtime.NumGoroutine()
	files := &counted{Engine: f.e}
	f.x.Engine = files
	for range 3 {
		if err := f.x.Pass(t.Context()); err == nil || err.Error() != "the git server did not answer in time" {
			t.Fatalf("err = %v", err)
		}
	}
	// the one skill has one file, read by the first pass only
	if files.files != 1 {
		t.Fatalf("%d files read", files.files)
	}
	c := must(ln.Accept())
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, c); err != nil {
		t.Fatalf("the connection was not closed: %v", err)
	}
	for end := time.Now().Add(10 * time.Second); runtime.NumGoroutine() > before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("goroutines: %d before, %d after", before, runtime.NumGoroutine())
		}
	}
}

// stopping ends the context of the pass at the first read of the given kind.
type stopping struct {
	*engine.Engine
	atFile bool
	stop   context.CancelFunc
}

func (s stopping) GetSkill(ctx context.Context, p skills.Principal, name string, version int) (skills.SkillDoc, error) {
	if !s.atFile {
		s.stop()
		return skills.SkillDoc{}, context.Canceled
	}
	return s.Engine.GetSkill(ctx, p, name, version)
}

func (s stopping) GetFile(context.Context, skills.Principal, string, string, int) (skills.File, error) {
	s.stop()
	return skills.File{}, context.Canceled
}

func TestAShutdownMidPassLeavesNoSkillOut(t *testing.T) {
	for name, atFile := range map[string]bool{"while fingerprinting": false, "while reading files": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.publish("a", "one")
			f.publish("b", "bee")
			ctx, stop := context.WithCancel(t.Context())
			f.x.Engine = stopping{f.e, atFile, stop}
			if err := f.x.Pass(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v", err)
			}
			if log := f.log.String(); log != "" {
				t.Fatalf("log = %s", log)
			}
		})
	}
}

func TestErrorsAreFixedText(t *testing.T) {
	cases := []struct {
		name  string
		spoil func(t *testing.T, f *fixture)
		want  string
	}{
		{"another host key", func(t *testing.T, f *fixture) {
			k, _ := newKey(t)
			f.x.Remote.HostKey = string(ssh.MarshalAuthorizedKey(k.PublicKey()))
		}, "the git server shows another host key than export.git.host_key"},
		{"a key the server does not take", func(t *testing.T, f *fixture) { _, f.x.Remote.KeyFile = newKey(t) },
			"the branch cannot be read: check the address, the network and that the key may read the repository"},
		{"not a key", func(t *testing.T, f *fixture) {
			f.x.Remote.KeyFile = filepath.Join(t.TempDir(), "key")
			if err := os.WriteFile(f.x.Remote.KeyFile, []byte("placeholder"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "the SSH key file cannot be read or holds no private key without a passphrase"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.publish("a", "one")
			c.spoil(t, f)
			if err := f.x.Pass(t.Context()); err == nil || err.Error() != c.want {
				t.Fatalf("err = %v", err)
			}
			f.backlog("1")
			if !strings.Contains(f.metrics(), "\nany_skills_git_export_last_success_timestamp_seconds 0\n") {
				t.Fatalf("metrics = %s", f.metrics())
			}
		})
	}
}
