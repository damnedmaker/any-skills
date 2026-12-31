// Package selfupdate replaces the running program with a signed release from
// GitHub. It holds nothing of one program: what differs is in Tool.
package selfupdate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	selfupdate "github.com/creativeprojects/go-selfupdate"
	"github.com/creativeprojects/go-selfupdate/update"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// Tool is what differs between the programs that carry this package.
type Tool struct {
	Name          string // Name of the binary and first part of the zip names.
	Repo          string // GitHub repository, owner/name.
	Package       string // What go install builds it from.
	Version       string // Version of the running program.
	Commit        string // Commit of the running program, "unknown" for a go install build.
	FirstSigned   string // First release with a signature, X.Y.Z.
	DowngradeHint string // What to do before going back to an older release.
}

// Updater finds, checks and installs releases of one tool.
type Updater struct {
	tool        Tool
	baseURL     string
	target      func() (string, error)
	inContainer func() bool
	trustedRoot func(context.Context) (root.TrustedMaterial, error)
	checks      []verify.VerifierOption
}

// New returns the updater of the running program.
func New(tool Tool) *Updater {
	return &Updater{
		tool:        tool,
		baseURL:     "https://github.com",
		target:      runningProgram,
		inContainer: inContainer,
		trustedRoot: fetchTrustedRoot,
		checks:      signatureChecks,
	}
}

const (
	maxTextBytes = 4 << 20
	maxZipBytes  = 512 << 20
)

var releaseRe = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$`)

// runningProgram is the file behind the running program, with symlinks followed
// so that the file is replaced and not a link to it.
func runningProgram() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// Latest is the version of the newest release, read from the redirect of the
// releases/latest page: the GitHub API would need a token or hit its rate limit.
func (u *Updater) Latest(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.baseURL+"/"+u.tool.Repo+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if releaseOf(r.URL) != "" || len(via) >= 5 {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("find the newest release: %w", err)
	}
	_ = resp.Body.Close()
	if loc, err := resp.Location(); err == nil && releaseOf(loc) != "" {
		return releaseOf(loc), nil
	}
	return "", fmt.Errorf("find the newest release: %s names none (%s)", req.URL, resp.Status)
}

// releaseOf is the X.Y.Z of a release page address, or "".
func releaseOf(u *url.URL) string {
	_, v, _ := strings.Cut(u.Path, "/releases/tag/v")
	if !releaseRe.MatchString(v) {
		return ""
	}
	return v
}

// install replaces the program with release version and returns its path. The
// signature of checksums.txt is checked unless skipSignature, the checksum of
// the zip always. On an error the old program is still in place.
func (u *Updater) install(ctx context.Context, version string, skipSignature bool) (string, error) {
	path, err := u.target()
	if err != nil {
		return "", fmt.Errorf("find the running program: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	sums, err := u.download(ctx, version, "checksums.txt", maxTextBytes)
	if err != nil {
		return "", err
	}
	if !skipSignature {
		bundle, err := u.download(ctx, version, "checksums.txt.sigstore.json", maxTextBytes)
		if err != nil {
			return "", fmt.Errorf("no signature: %w", err)
		}
		if err := u.verifySignature(ctx, version, sums, bundle); err != nil {
			return "", fmt.Errorf("signature of checksums.txt: %w", err)
		}
	}
	asset := fmt.Sprintf("%s_%s_%s_%s.zip", u.tool.Name, version, runtime.GOOS, runtime.GOARCH)
	zip, err := u.download(ctx, version, asset, maxZipBytes)
	if err != nil {
		return "", err
	}
	if err := new(selfupdate.ChecksumValidator).Validate(asset, zip, sums); err != nil {
		return "", fmt.Errorf("checksum of %s: %w", asset, err)
	}
	program, err := selfupdate.DecompressCommand(bytes.NewReader(zip), asset, u.tool.Name, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return "", err
	}
	dir, name := filepath.Split(path)
	unpacked := filepath.Join(dir, "."+name+".new") // where Apply writes; it would reuse a file or follow a link there
	if err := os.Remove(unpacked); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("remove what an earlier update left: %w", err)
	}
	if err := update.Apply(program, update.Options{TargetPath: path, TargetMode: info.Mode().Perm()}); err != nil {
		if update.RollbackError(err) != nil {
			return "", fmt.Errorf("replace %s: %w; the old program is now %s", path, err, filepath.Join(dir, "."+name+".old"))
		}
		_ = os.Remove(unpacked) // what a full disk leaves
		return "", fmt.Errorf("replace %s: %w", path, err)
	}
	// The umask took bits from the new file. It is in place and ours, so a failure here is no failed update.
	_ = os.Chmod(path, info.Mode().Perm())
	return path, nil
}

// download reads one file of a release into memory.
func (u *Updater) download(ctx context.Context, version, name string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/%s/releases/download/v%s/%s", u.baseURL, u.tool.Repo, version, name), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s of v%s: %s", name, version, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = errors.New("file is too large")
	}
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", name, err)
	}
	return b, nil
}
