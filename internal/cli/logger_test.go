package cli_test

import (
	"bytes"
	"database/sql"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/szymonrychu/any-skills/internal/cli"
)

func TestSchemaWarningUsesConfiguredLogger(t *testing.T) {
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "x.db")
	cfg := filepath.Join(dir, "cfg.yaml")
	yaml := "log: {format: json}\ndatabase: {url: 'file:" + dbFile + "', unsafe_allow_newer_schema: true}\n"
	if err := os.WriteFile(cfg, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	stdLog := log.Writer()
	var stderr bytes.Buffer
	migrate := func() {
		t.Helper()
		cmd := cli.NewRootCmd()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"--config", cfg, "migrate"})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	}
	migrate()
	db, err := sql.Open("sqlite", "file:"+dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("INSERT INTO goose_db_version (version_id, is_applied) VALUES (99999, 1)"); err != nil {
		t.Fatal(err)
	}
	migrate()
	if want := `"msg":"database schema is newer than this binary knows"`; !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr %q, want a JSON line with %s", stderr.String(), want)
	}
	if log.Writer() != stdLog {
		t.Error("the std log package was redirected")
	}
}
