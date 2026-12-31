package selfupdate

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"google.golang.org/protobuf/encoding/protojson"
)

const oldProgram = "old program"

func signerOf(version string) string {
	return "https://github.com/example/demo/.github/workflows/release.yml@refs/tags/v" + version
}

// fakeReleases serves release files by "<version>/<name>" the way github.com does.
type fakeReleases struct {
	latest string
	files  map[string][]byte
	ca     *ca.VirtualSigstore
}

// newUpdater returns an updater of the program demo, the releases it sees and
// the file it replaces.
func newUpdater(t *testing.T) (*Updater, *fakeReleases, string) {
	t.Helper()
	virtual, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeReleases{files: map[string][]byte{}, ca: virtual}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /example/demo/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		to := "/example/demo/releases"
		if f.latest != "" {
			to += "/tag/v" + f.latest
		}
		http.Redirect(w, r, to, http.StatusFound)
	})
	mux.HandleFunc("GET /example/demo/releases/download/{tag}/{name}", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("a token was sent")
		}
		b, ok := f.files[strings.TrimPrefix(r.PathValue("tag"), "v")+"/"+r.PathValue("name")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	path := filepath.Join(t.TempDir(), "renamed-demo")
	if err := os.WriteFile(path, []byte(oldProgram), 0o755); err != nil {
		t.Fatal(err)
	}
	u := New(Tool{
		Name: "demo", Repo: "example/demo", Package: "example.com/demo/cmd/demo",
		Version: "1.0.0", Commit: "0123abc", FirstSigned: "0.9.0", DowngradeHint: "Migrate down first",
	})
	u.inContainer = func() bool { return false }
	u.baseURL = srv.URL
	u.target = func() (string, error) { return path, nil }
	u.trustedRoot = func(context.Context) (root.TrustedMaterial, error) { return virtual, nil }
	// The certificates of the test authority have no certificate log entry;
	// TestRealReleaseSignature covers that check.
	u.checks = []verify.VerifierOption{verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1)}
	return u, f, path
}

func zipName(version string) string {
	return fmt.Sprintf("demo_%s_%s_%s.zip", version, runtime.GOOS, runtime.GOARCH)
}

// add publishes a signed release whose program is "program <version>".
func (f *fakeReleases) add(t *testing.T, version string) {
	t.Helper()
	name := "demo"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for file, text := range map[string]string{"README.md": "readme", name: "program " + version} {
		w, err := z.Create(file)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(text))
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	sums := fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(buf.Bytes()), zipName(version))
	f.latest = version
	f.files[version+"/"+zipName(version)] = buf.Bytes()
	f.files[version+"/checksums.txt"] = sums
	f.files[version+"/checksums.txt.sigstore.json"] = f.sign(t, signerOf(version), issuer, sums)
}

// sign returns the bundle file of a signature on data by the given identity.
func (f *fakeReleases) sign(t *testing.T, signer, tokenIssuer string, data []byte) []byte {
	t.Helper()
	entity, err := f.ca.Sign(signer, tokenIssuer, data)
	if err != nil {
		t.Fatal(err)
	}
	content, _ := entity.VerificationContent()
	signature, _ := entity.SignatureContent()
	entries, _ := entity.TlogEntries()
	b := &protobundle.Bundle{
		// The test log gives an inclusion promise and no proof, which is bundle v0.1.
		MediaType: "application/vnd.dev.sigstore.bundle+json;version=0.1",
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_Certificate{Certificate: &protocommon.X509Certificate{RawBytes: content.Certificate().Raw}},
		},
		Content: &protobundle.Bundle_MessageSignature{MessageSignature: &protocommon.MessageSignature{
			MessageDigest: &protocommon.HashOutput{Algorithm: protocommon.HashAlgorithm_SHA2_256, Digest: signature.(*bundle.MessageSignature).Digest()},
			Signature:     signature.Signature(),
		}},
	}
	for _, e := range entries {
		// The entry of the test log lacks what only its JSON form carries.
		entry := e.TransparencyLogEntry()
		promise, err := f.ca.RekorSignPayload(tlog.RekorPayload{
			Body: base64.StdEncoding.EncodeToString(entry.CanonicalizedBody), IntegratedTime: entry.IntegratedTime,
			LogIndex: entry.LogIndex, LogID: hex.EncodeToString(entry.LogId.KeyId),
		})
		if err != nil {
			t.Fatal(err)
		}
		entry.KindVersion = &protorekor.KindVersion{Kind: "hashedrekord", Version: "0.0.1"}
		entry.InclusionPromise = &protorekor.InclusionPromise{SignedEntryTimestamp: promise}
		b.VerificationMaterial.TlogEntries = append(b.VerificationMaterial.TlogEntries, entry)
	}
	out, err := protojson.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// wantProgram checks the text of the program and that nothing else is left next to it.
func wantProgram(t *testing.T, path, text string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != text {
		t.Errorf("program is %q (%v), want %q", got, err, text)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Errorf("files left next to the program: %v", entries)
	}
}

func TestLatest(t *testing.T) {
	u, f, _ := newUpdater(t)
	if v, err := u.Latest(t.Context()); err == nil {
		t.Errorf("no release: got %q", v)
	}
	f.latest = "1.10.0"
	if v, err := u.Latest(t.Context()); err != nil || v != "1.10.0" {
		t.Errorf("got %q, %v", v, err)
	}
}

func TestInstallReplacesTheProgram(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "placeholder")
	u, f, path := newUpdater(t)
	f.add(t, "1.1.0")
	// More than the usual umask leaves of a new file.
	if err := os.Chmod(path, 0o777); err != nil {
		t.Fatal(err)
	}
	got, err := u.install(t.Context(), "1.1.0", false)
	if err != nil || got != path {
		t.Fatalf("got %q, %v", got, err)
	}
	wantProgram(t, path, "program 1.1.0")
	if st, _ := os.Stat(path); runtime.GOOS != "windows" && st.Mode().Perm() != 0o777 {
		t.Errorf("mode %v", st.Mode())
	}
}

func TestInstallFailureKeepsTheProgram(t *testing.T) {
	const v = "1.1.0"
	sums, bundleFile, zipFile := v+"/checksums.txt", v+"/checksums.txt.sigstore.json", v+"/"+zipName(v)
	resign := func(t *testing.T, f *fakeReleases) {
		f.files[bundleFile] = f.sign(t, signerOf(v), issuer, f.files[sums])
	}
	for name, tc := range map[string]struct {
		spoil func(t *testing.T, u *Updater, f *fakeReleases)
		want  string
	}{
		"no release":   {func(_ *testing.T, _ *Updater, f *fakeReleases) { clear(f.files) }, "404"},
		"no signature": {func(_ *testing.T, _ *Updater, f *fakeReleases) { delete(f.files, bundleFile) }, "no signature"},
		"no signature in the bundle": {func(_ *testing.T, _ *Updater, f *fakeReleases) {
			f.files[bundleFile] = []byte("{}")
		}, "signature of checksums.txt"},
		"changed checksums": {func(_ *testing.T, _ *Updater, f *fakeReleases) {
			f.files[sums] = append(f.files[sums], '\n')
		}, "signature of checksums.txt"},
		"signed at another tag": {func(t *testing.T, _ *Updater, f *fakeReleases) {
			f.files[bundleFile] = f.sign(t, signerOf("1.0.0"), issuer, f.files[sums])
		}, "signature of checksums.txt"},
		"signed with another token issuer": {func(t *testing.T, _ *Updater, f *fakeReleases) {
			f.files[bundleFile] = f.sign(t, signerOf(v), "https://issuer.example.com", f.files[sums])
		}, "signature of checksums.txt"},
		"signed by another authority": {func(t *testing.T, _ *Updater, f *fakeReleases) {
			other, err := ca.NewVirtualSigstore()
			if err != nil {
				t.Fatal(err)
			}
			f.files[bundleFile] = (&fakeReleases{ca: other}).sign(t, signerOf(v), issuer, f.files[sums])
		}, "signature of checksums.txt"},
		"no trust root": {func(_ *testing.T, u *Updater, _ *fakeReleases) {
			u.trustedRoot = func(context.Context) (root.TrustedMaterial, error) { return nil, context.DeadlineExceeded }
		}, "trust root"},
		"no zip": {func(_ *testing.T, _ *Updater, f *fakeReleases) { delete(f.files, zipFile) }, "404"},
		"changed zip": {func(_ *testing.T, _ *Updater, f *fakeReleases) {
			f.files[zipFile] = append(f.files[zipFile], 0)
		}, "checksum of"},
		"zip not listed": {func(t *testing.T, _ *Updater, f *fakeReleases) {
			f.files[sums] = bytes.ReplaceAll(f.files[sums], []byte("demo_"), []byte("other_"))
			resign(t, f)
		}, "checksum of"},
		"no program in the zip": {func(t *testing.T, _ *Updater, f *fakeReleases) {
			f.files[zipFile] = []byte("no zip")
			f.files[sums] = fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(f.files[zipFile]), zipName(v))
			resign(t, f)
		}, "zip"},
	} {
		t.Run(name, func(t *testing.T) {
			u, f, path := newUpdater(t)
			f.add(t, v)
			tc.spoil(t, u, f)
			if _, err := u.install(t.Context(), v, false); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want one with %q", err, tc.want)
			}
			wantProgram(t, path, oldProgram)
		})
	}
}

func TestInstallInReadOnlyDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("directory permissions do not bind here")
	}
	u, f, path := newUpdater(t)
	f.add(t, "1.1.0")
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := u.install(t.Context(), "1.1.0", false); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("error %v", err)
	}
	wantProgram(t, path, oldProgram)
}

func TestInstallDoesNotReuseALeftover(t *testing.T) {
	leftover := func(path string) string { return filepath.Join(filepath.Dir(path), ".renamed-demo.new") }
	t.Run("symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks need a privilege")
		}
		u, f, path := newUpdater(t)
		f.add(t, "1.1.0")
		other := filepath.Join(t.TempDir(), "other")
		if err := errors.Join(os.WriteFile(other, []byte("other"), 0o600), os.Symlink(other, leftover(path))); err != nil {
			t.Fatal(err)
		}
		if _, err := u.install(t.Context(), "1.1.0", false); err != nil {
			t.Fatal(err)
		}
		wantProgram(t, path, "program 1.1.0")
		wantProgram(t, other, "other")
		if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() {
			t.Errorf("the program is no regular file: %v, %v", st, err)
		}
	})
	t.Run("cannot be removed", func(t *testing.T) {
		u, f, path := newUpdater(t)
		f.add(t, "1.1.0")
		if err := os.MkdirAll(filepath.Join(leftover(path), "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := u.install(t.Context(), "1.1.0", false); err == nil || !strings.Contains(err.Error(), "remove") {
			t.Errorf("error %v", err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != oldProgram {
			t.Errorf("program is %q (%v)", got, err)
		}
	})
}

func TestTrustRootDownloadStopsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := fetchTrustedRoot(ctx); err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Errorf("error %v", err)
	}
}

func TestSkippedSignatureStillChecksTheZip(t *testing.T) {
	u, f, path := newUpdater(t)
	f.add(t, "0.9.0")
	delete(f.files, "0.9.0/checksums.txt.sigstore.json")
	file := "0.9.0/" + zipName("0.9.0")
	good := f.files[file]
	f.files[file] = append(bytes.Clone(good), 0)
	if _, err := u.install(t.Context(), "0.9.0", true); err == nil || !strings.Contains(err.Error(), "checksum of") {
		t.Errorf("error %v", err)
	}
	wantProgram(t, path, oldProgram)
	f.files[file] = good
	if _, err := u.install(t.Context(), "0.9.0", true); err != nil {
		t.Fatal(err)
	}
	wantProgram(t, path, "program 0.9.0")
}

// TestRealReleaseSignature checks the signature file of a published release
// with the checks and the signer name the program uses, against a saved trust root.
func TestRealReleaseSignature(t *testing.T) {
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	u := New(Tool{Name: "any-skills", Repo: "damnedmaker/any-skills"})
	u.trustedRoot = func(context.Context) (root.TrustedMaterial, error) {
		return root.NewTrustedRootFromJSON(read("trusted_root.json"))
	}
	sums, signature := read("checksums.txt"), read("checksums.txt.sigstore.json")
	if err := u.verifySignature(t.Context(), "0.19.0", sums, signature); err != nil {
		t.Fatal(err)
	}
	if u.verifySignature(t.Context(), "0.19.1", sums, signature) == nil {
		t.Error("accepted as the signature of another version")
	}
	if u.verifySignature(t.Context(), "0.19.0", append(sums, '\n'), signature) == nil {
		t.Error("accepted for other checksums")
	}
}
