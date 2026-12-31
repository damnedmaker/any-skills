package selfupdate

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/theupdateframework/go-tuf/v2/metadata/fetcher"
)

// issuer is the token issuer of GitHub Actions, named in every release certificate.
const issuer = "https://token.actions.githubusercontent.com"

// signatureChecks asks for what cosign asks: a certificate from the public log,
// an entry in the signature log and a trusted time for it.
var signatureChecks = []verify.VerifierOption{
	verify.WithSignedCertificateTimestamps(1),
	verify.WithTransparencyLog(1),
	verify.WithObserverTimestamps(1),
}

// verifySignature checks that release.yml of the repository, at the tag of
// version, signed checksums.
func (u *Updater) verifySignature(ctx context.Context, version string, checksums, signature []byte) error {
	var b bundle.Bundle
	if err := b.UnmarshalJSON(signature); err != nil {
		return err
	}
	signer := fmt.Sprintf("https://github.com/%s/.github/workflows/release.yml@refs/tags/v%s", u.tool.Repo, version)
	identity, err := verify.NewShortCertificateIdentity(issuer, "", signer, "")
	if err != nil {
		return err
	}
	trusted, err := u.trustedRoot(ctx)
	if err != nil {
		return fmt.Errorf("fetch the Sigstore trust root: %w", err)
	}
	v, err := verify.NewVerifier(trusted, u.checks...)
	if err != nil {
		return err
	}
	_, err = v.Verify(&b, verify.NewPolicy(verify.WithArtifact(bytes.NewReader(checksums)), verify.WithCertificateIdentity(identity)))
	return err
}

// fetchTrustedRoot downloads the public Sigstore keys over TUF and keeps nothing on disk.
func fetchTrustedRoot(ctx context.Context) (root.TrustedMaterial, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	f := fetcher.NewDefaultFetcher()
	f.SetHTTPClient(&http.Client{Transport: contextTransport{ctx}})
	return root.FetchTrustedRootWithOptions(tuf.DefaultOptions().WithDisableLocalCache().WithFetcher(f))
}

// contextTransport ends every request with ctx, which the TUF client cannot be given.
type contextTransport struct{ ctx context.Context }

func (t contextTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return http.DefaultTransport.RoundTrip(r.WithContext(t.ctx))
}
