package selfupdate

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRun(t *testing.T) {
	container := func(u *Updater) { u.inContainer = func() bool { return true } }
	build := func(version, commit string) func(*Updater) {
		return func(u *Updater) { u.tool.Version, u.tool.Commit = version, commit }
	}
	for name, tc := range map[string]struct {
		setup   func(*Updater)
		latest  string // default 1.1.0
		opts    Options
		want    Result // Path is filled in by the test
		out     string // part of the output
		err     string // part of the error
		usage   bool
		program string // default: not replaced
	}{
		"newest":              {want: Result{Version: "1.1.0", Upgraded: true}, out: "updated demo from 1.0.0 to 1.1.0", program: "program 1.1.0"},
		"already newest":      {latest: "1.0.0", out: "up to date"},
		"newer than newest":   {latest: "0.9.5", out: "up to date"},
		"chosen":              {opts: Options{Version: "v1.0.5"}, want: Result{Version: "1.0.5", Upgraded: true}, program: "program 1.0.5"},
		"chosen is running":   {opts: Options{Version: "1.0.0"}, out: "already installed"},
		"not a version":       {opts: Options{Version: "../1"}, err: "not X.Y.Z", usage: true},
		"older":               {opts: Options{Version: "0.9.5"}, err: "--allow-downgrade to install it. Migrate down first"},
		"older, allowed":      {opts: Options{Version: "0.9.5", AllowDowngrade: true}, want: Result{Version: "0.9.5"}, program: "program 0.9.5"},
		"unsigned":            {opts: Options{Version: "0.8.0", AllowDowngrade: true}, err: "--skip-signature"},
		"unsigned, skipped":   {opts: Options{Version: "0.8.0", AllowDowngrade: true, SkipSignature: true}, want: Result{Version: "0.8.0"}, program: "program 0.8.0"},
		"skip on newest":      {opts: Options{SkipSignature: true}, err: "--skip-signature needs", usage: true},
		"skip on signed":      {opts: Options{Version: "0.9.0", AllowDowngrade: true, SkipSignature: true}, err: "--skip-signature needs", usage: true},
		"container":           {setup: container, err: "update the image"},
		"go install":          {setup: build("v1.0.0", "unknown"), err: "'go install example.com/demo/cmd/demo@latest'"},
		"go install, chosen":  {setup: build("v1.0.0", "unknown"), opts: Options{Version: "1.0.5"}, err: "cmd/demo@v1.0.5'"},
		"development":         {setup: build("dev", "unknown"), err: "development build"},
		"pseudo-version":      {setup: build("v1.0.1-0.20261231000000-0123456789ab", "unknown"), err: "development build"},
		"changed checkout":    {setup: build("v1.0.0+dirty", "0123abc"), err: "development build"},
		"checkout at a tag":   {setup: build("v1.0.0", "0123abc"), err: "development build"},
		"check":               {opts: Options{Check: true}, out: "current: 1.0.0\nnewest: 1.1.0\n"},
		"check in container":  {setup: container, opts: Options{Check: true}, out: "newest: 1.1.0"},
		"check on dev":        {setup: build("dev", "unknown"), opts: Options{Check: true}, out: "current: dev\nnewest: 1.1.0"},
		"check on go install": {setup: build("v1.0.0", "unknown"), opts: Options{Check: true}, out: "current: 1.0.0\n"},
	} {
		t.Run(name, func(t *testing.T) {
			u, f, path := newUpdater(t)
			for _, v := range []string{"0.8.0", "0.9.0", "0.9.5", "1.0.0", "1.0.5", "1.1.0"} {
				f.add(t, v)
			}
			delete(f.files, "0.8.0/checksums.txt.sigstore.json")
			if tc.latest != "" {
				f.latest = tc.latest
			}
			if tc.setup != nil {
				tc.setup(u)
			}
			if tc.program == "" {
				tc.program = oldProgram
			} else {
				tc.want.Path = path
			}
			var out bytes.Buffer
			got, err := u.Run(t.Context(), tc.opts, &out)
			if got != tc.want || !strings.Contains(out.String(), tc.out) {
				t.Errorf("got %+v, output %q", got, out.String())
			}
			if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) || errors.Is(err, ErrUsage) != tc.usage {
				t.Errorf("error %v", err)
			}
			wantProgram(t, path, tc.program)
		})
	}
}

func TestInContainer(t *testing.T) {
	files := containerFiles
	t.Cleanup(func() { containerFiles = files })
	containerFiles = []string{filepath.Join(t.TempDir(), "missing"), t.TempDir()}
	t.Setenv("container", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if !inContainer() {
		t.Error("an existing marker does not count")
	}
	containerFiles = containerFiles[:1]
	if inContainer() {
		t.Error("a container without any marker")
	}
	for _, name := range []string{"container", "KUBERNETES_SERVICE_HOST"} {
		t.Setenv("container", "")
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		t.Setenv(name, "x")
		if !inContainer() {
			t.Errorf("%s does not count", name)
		}
	}
}

func TestNotice(t *testing.T) {
	yes := func() bool { return true }
	notice := func(u *Updater, cache string, enabled func() bool) string {
		var out bytes.Buffer
		u.Notice(t.Context(), cache, enabled, &out)
		return out.String()
	}
	t.Run("once a day", func(t *testing.T) {
		u, f, _ := newUpdater(t)
		f.latest = "1.1.0"
		cache := t.TempDir()
		if got := notice(u, cache, yes); got != "demo 1.1.0 is available, this is 1.0.0; run 'demo self-update'\n" {
			t.Errorf("first: %q", got)
		}
		if got := notice(u, cache, yes); got != "" {
			t.Errorf("second: %q", got)
		}
		yesterday := time.Now().Add(-25 * time.Hour)
		if err := os.Chtimes(filepath.Join(cache, "demo", "update-check"), yesterday, yesterday); err != nil {
			t.Fatal(err)
		}
		if got := notice(u, cache, yes); got == "" {
			t.Error("silent on the next day")
		}
	})
	t.Run("go install", func(t *testing.T) {
		u, f, _ := newUpdater(t)
		f.latest, u.tool.Version, u.tool.Commit = "1.1.0", "v1.0.0", "unknown"
		if got := notice(u, t.TempDir(), yes); !strings.Contains(got, "go install example.com/demo/cmd/demo@latest") {
			t.Errorf("got %q", got)
		}
	})
	for name, silent := range map[string]func(t *testing.T, u *Updater, f *fakeReleases) (string, func() bool){
		"up to date": func(t *testing.T, _ *Updater, f *fakeReleases) (string, func() bool) {
			f.latest = "1.0.0"
			return t.TempDir(), yes
		},
		"turned off": func(t *testing.T, _ *Updater, _ *fakeReleases) (string, func() bool) {
			return t.TempDir(), func() bool { return false }
		},
		"development build": func(t *testing.T, u *Updater, _ *fakeReleases) (string, func() bool) {
			u.tool.Version = "dev"
			return t.TempDir(), yes
		},
		"no answer": func(t *testing.T, u *Updater, _ *fakeReleases) (string, func() bool) {
			u.baseURL = "http://127.0.0.1:1"
			return t.TempDir(), yes
		},
		"no cache": func(t *testing.T, _ *Updater, _ *fakeReleases) (string, func() bool) {
			file := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return file, yes
		},
	} {
		t.Run(name, func(t *testing.T) {
			u, f, _ := newUpdater(t)
			f.latest = "1.1.0"
			cache, enabled := silent(t, u, f)
			if got := notice(u, cache, enabled); got != "" {
				t.Errorf("got %q", got)
			}
		})
	}
}
