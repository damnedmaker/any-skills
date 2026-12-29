package auth_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/szymonrychu/any-skills/internal/auth"
	"github.com/szymonrychu/any-skills/internal/config"
	"github.com/szymonrychu/any-skills/internal/engine"
	"github.com/szymonrychu/any-skills/internal/login"
	"github.com/szymonrychu/any-skills/internal/migrations"
	"github.com/szymonrychu/any-skills/internal/skills"
)

// TestDexLogin signs in through a running Dex (testdata/dex.yaml, started by
// scripts/dex-test.sh), whose tokens carry no typ claim.
func TestDexLogin(t *testing.T) {
	issuer := os.Getenv("ANY_SKILLS_TEST_DEX_ISSUER")
	if issuer == "" {
		t.Skip("ANY_SKILLS_TEST_DEX_ISSUER is not set; mise run test:dex")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	// The test Dex approves at once, so fetching the URL is the whole sign-in.
	open := func(u string) error {
		go func() {
			resp, err := http.Get(u)
			if err != nil {
				t.Error("sign-in request failed")
				cancel()
				return
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("sign-in ended with %s", resp.Status)
				cancel()
			}
		}()
		return nil
	}
	// Dex puts groups in a token only when the groups scope is asked for, and
	// issues a refresh token only for offline_access.
	e, err := login.Browser(ctx, login.Params{Issuer: issuer, ClientID: "any-skills", ExtraScopes: []string{"groups", "offline_access"}}, io.Discard, open)
	if err != nil {
		t.Fatal(err)
	}
	if e.RefreshToken == "" {
		t.Fatal("no refresh token")
	}

	// "authors" is the group of the user of Dex's mockCallback connector.
	cfg := config.Default()
	cfg.Database.URL = migrations.FileURI(filepath.Join(t.TempDir(), "any-skills.db"))
	cfg.Tenancy.Tenants = []config.TenantConfig{{Name: "team", Groups: []string{"authors"}, Access: config.Access{Readers: []string{"authors"}}}}
	eng, err := engine.New(ctx, &cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	for _, check := range []string{config.TokenTypeBearer, config.TokenTypeNone} {
		a := config.Auth{OIDC: config.OIDC{Issuer: issuer, Audience: "any-skills", TokenTypeCheck: check}, Claims: cfg.Auth.Claims}
		v, err := auth.New(ctx, a, cfg.Tenancy, eng.Resolve)
		if err != nil {
			t.Fatal(err)
		}
		p, err := authenticate(v, "Bearer "+e.AccessToken, "")
		if check == config.TokenTypeNone {
			if err != nil || p.Subject == "" {
				t.Fatalf("%s: %v", check, err)
			}
			if _, err := eng.SearchSkills(ctx, p, "anything", 0); err != nil {
				t.Fatalf("%s: read: %v", check, err)
			}
			continue
		}
		var ue *skills.Unauthenticated
		if !errors.As(err, &ue) || ue.Reason != "not an access token" {
			t.Fatalf("%s: err = %v, want the token type refused", check, err)
		}
	}
}
