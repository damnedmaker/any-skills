package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/damnedmaker/any-skills/internal/selfupdate"
)

// childEnv makes the test binary play the new release that self-update runs.
const childEnv = "SELF_UPDATE_TEST_CHILD"

func TestMain(m *testing.M) {
	switch os.Getenv(childEnv) {
	case "":
		os.Exit(m.Run())
	case "fail":
		os.Exit(3)
	}
	fmt.Println("child", os.Args[1:])
}

type fakeUpdater struct {
	res    selfupdate.Result
	err    error
	notice bool // whether Notice was called with the notice enabled
}

func (f *fakeUpdater) Run(context.Context, selfupdate.Options, io.Writer) (selfupdate.Result, error) {
	return f.res, f.err
}

func (f *fakeUpdater) Notice(_ context.Context, _ string, enabled func() bool, _ io.Writer) {
	f.notice = enabled()
}

func runWith(t *testing.T, u updater, args ...string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	for name, v := range map[string]string{
		"HOME": dir, "XDG_CONFIG_HOME": dir, "XDG_CACHE_HOME": dir, "LocalAppData": dir,
		"ANY_SKILLS_DIR": "", "ANY_SKILLS_CONFIG": "", "ANY_SKILLS_TENANT": "",
	} {
		t.Setenv(name, v)
	}
	t.Chdir(dir)
	cmd := NewRootCmd(func(d *rootDeps) { d.updater = u })
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestSelfUpdateMigrates(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	upgraded := selfupdate.Result{Version: "9.9.9", Path: self, Upgraded: true}
	for name, tc := range map[string]struct {
		yaml  string
		args  []string
		res   selfupdate.Result
		child string
		out   string // expected arguments after --config, "" when nothing may run
		err   string
	}{
		"database":              {res: upgraded, out: "migrate"},
		"database of a tenant":  {res: upgraded, args: []string{"--tenant", "acme"}, out: "--tenant=acme migrate"},
		"no database of tenant": {res: upgraded, args: []string{"--tenant", "other"}},
		"remote":                {res: upgraded, yaml: "remote: {url: 'https://skills.example.com'}\n"},
		"downgrade":             {res: selfupdate.Result{Version: "0.0.1", Path: self}},
		"nothing replaced":      {},
		"migrate fails":         {res: upgraded, child: "fail", err: "updated to 9.9.9, but the database was not migrated"},
		"config does not load":  {res: upgraded, yaml: "nonsense: 1\n", err: "updated to 9.9.9, but the database was not migrated"},
	} {
		t.Run(name, func(t *testing.T) {
			data := t.TempDir()
			if err := os.MkdirAll(filepath.Join(data, "tenants"), 0o700); err != nil {
				t.Fatal(err)
			}
			cfg := filepath.Join(data, "cfg.yaml")
			for file, text := range map[string]string{
				cfg:                                  "data_dir: '" + data + "'\n" + tc.yaml,
				filepath.Join(data, "any-skills.db"): "", filepath.Join(data, "tenants", "acme.db"): "",
			} {
				if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv(childEnv, "ok")
			if tc.child != "" {
				t.Setenv(childEnv, tc.child)
			}
			out, err := runWith(t, &fakeUpdater{res: tc.res}, append([]string{"self-update", "--config", cfg}, tc.args...)...)
			want := ""
			if tc.out != "" {
				want = "child [--config=" + cfg + " " + tc.out + "]\n"
			}
			if out != want {
				t.Errorf("output %q, want %q", out, want)
			}
			if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Errorf("error %v", err)
			}
			if _, err := os.Stat(filepath.Join(data, "tenants", "other.db")); err == nil {
				t.Error("a database was created")
			}
		})
	}
}

func TestSelfUpdateWrongFlagsAreUsageErrors(t *testing.T) {
	_, err := runWith(t, &fakeUpdater{err: fmt.Errorf("%w: x", selfupdate.ErrUsage)}, "self-update")
	if ExitCode(err) != ExitUsage {
		t.Errorf("error %v", err)
	}
}

func TestUpdateNotice(t *testing.T) {
	for args, want := range map[string]bool{
		"version": true, "config schema": true,
		"self-update": false, "completion bash": false, "__complete ver": false,
	} {
		u := &fakeUpdater{}
		if _, err := runWith(t, u, strings.Fields(args)...); err != nil || u.notice != want {
			t.Errorf("%s: notice %v (error %v), want %v", args, u.notice, err, want)
		}
	}
	t.Setenv("ANY_SKILLS_UPDATE__NOTICE", "false")
	u := &fakeUpdater{}
	if _, err := runWith(t, u, "version"); err != nil || u.notice {
		t.Errorf("turned off: notice %v (error %v)", u.notice, err)
	}
}
