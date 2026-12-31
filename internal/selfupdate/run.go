package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// ErrUsage marks options that do not fit together.
var ErrUsage = errors.New("invalid flags")

// Options are the flags of self-update.
type Options struct {
	Version        string // Release to install, X.Y.Z; empty means the newest.
	AllowDowngrade bool   // Install a release older than the running one.
	SkipSignature  bool   // Install a release from before the first signed one.
	Check          bool   // Only print the running and the newest version.
}

// Result says what Run did.
type Result struct {
	Version  string // The version installed; empty when nothing was replaced.
	Path     string // The replaced program.
	Upgraded bool   // The installed version is newer than the running one.
}

// runTimeout bounds finding and downloading a release.
const runTimeout = 10 * time.Minute

// Run updates the program as opts say and reports to w.
func (u *Updater) Run(ctx context.Context, opts Options, w io.Writer) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	t := u.tool
	want := strings.TrimPrefix(opts.Version, "v")
	if want != "" && !releaseRe.MatchString(want) {
		return Result{}, fmt.Errorf("%w: --version %q is not X.Y.Z", ErrUsage, opts.Version)
	}
	if opts.SkipSignature && (want == "" || !older(want, t.FirstSigned)) {
		return Result{}, fmt.Errorf("%w: --skip-signature needs --version with a release before %s, the first signed one", ErrUsage, t.FirstSigned)
	}
	current := strings.TrimPrefix(t.Version, "v")
	if opts.Check {
		newest, err := u.Latest(ctx)
		if err != nil {
			return Result{}, err
		}
		_, err = fmt.Fprintf(w, "current: %s\nnewest: %s\n", current, newest)
		return Result{}, err
	}
	if err := u.refusal(want); err != nil {
		return Result{}, err
	}
	if want == "" {
		newest, err := u.Latest(ctx)
		if err != nil {
			return Result{}, err
		}
		if !older(current, newest) {
			_, err = fmt.Fprintf(w, "%s %s is up to date (newest release: %s)\n", t.Name, current, newest)
			return Result{}, err
		}
		want = newest
	}
	switch {
	case want == current:
		_, err := fmt.Fprintf(w, "%s %s is already installed\n", t.Name, current)
		return Result{}, err
	case older(want, current) && !opts.AllowDowngrade:
		return Result{}, fmt.Errorf("%s is older than the running %s; repeat with --allow-downgrade to install it. %s", want, current, t.DowngradeHint)
	case older(want, t.FirstSigned) && !opts.SkipSignature:
		return Result{}, fmt.Errorf("%s has no signature (the first signed release is %s); repeat with --skip-signature to install it on its checksum alone", want, t.FirstSigned)
	}
	path, err := u.install(ctx, want, opts.SkipSignature)
	if err != nil {
		return Result{}, fmt.Errorf("%s was not updated from %s to %s: %w", t.Name, current, want, err)
	}
	_, err = fmt.Fprintf(w, "updated %s from %s to %s (%s)\na server or MCP process that is running keeps %s until it is restarted\n", t.Name, current, want, path, current)
	return Result{Version: want, Path: path, Upgraded: older(current, want)}, err
}

func older(a, b string) bool { return semver.Compare("v"+a, "v"+b) < 0 }

// released reports whether the running program is a build of a release: made by
// the release workflow, or by go install, which knows a version and no commit.
func (u *Updater) released() (byWorkflow, byGoInstall bool) {
	v, tagged := strings.CutPrefix(u.tool.Version, "v")
	known := u.tool.Commit != "" && u.tool.Commit != "unknown"
	return releaseRe.MatchString(v) && !tagged && known, releaseRe.MatchString(v) && tagged && !known
}

// refusal says why the running program cannot replace itself with version
// ("" for the newest) and what to do instead; nil when it can.
func (u *Updater) refusal(version string) error {
	byWorkflow, byGoInstall := u.released()
	switch {
	case u.inContainer():
		return errors.New("this runs in a container: update the image instead")
	case byGoInstall:
		at := "latest"
		if version != "" {
			at = "v" + version
		}
		return fmt.Errorf("this was installed with go install: run 'go install %s@%s'", u.tool.Package, at)
	case !byWorkflow:
		return fmt.Errorf("this is a development build (%s): install a release first", u.tool.Version)
	}
	return nil
}

// containerFiles exist in containers of Docker, Podman and Kubernetes.
var containerFiles = []string{"/.dockerenv", "/run/.containerenv", "/var/run/secrets/kubernetes.io/serviceaccount"}

func inContainer() bool {
	for _, f := range containerFiles {
		if _, err := os.Stat(f); err == nil {
			return true
		}
	}
	return os.Getenv("container") != "" || os.Getenv("KUBERNETES_SERVICE_HOST") != ""
}
