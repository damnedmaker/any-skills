package engine_test

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/szymonrychu/any-skills/internal/backup"
	"github.com/szymonrychu/any-skills/internal/config"
	"github.com/szymonrychu/any-skills/internal/engine"
	"github.com/szymonrychu/any-skills/internal/migrations"
)

// An export of a newer database holds only this binary's tables and columns.
func TestExportOfNewerDatabaseCarriesThisBinarysVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "skills.db")
	cfg := config.Default()
	cfg.Database = config.Database{Driver: "sqlite", URL: "file:" + path, UnsafeAllowNewerSchema: true}
	open := func() *engine.Engine { return must(engine.New(t.Context(), &cfg, "")) }
	_ = open().Close()
	db := must(sql.Open("sqlite", "file:"+path))
	defer func() { _ = db.Close() }()
	must(db.Exec("INSERT INTO goose_db_version (version_id, is_applied) VALUES (99999, true)"))

	e := open()
	defer func() { _ = e.Close() }()
	p := e.LocalPrincipal()
	p.Admin = true
	var buf bytes.Buffer
	rep := must(e.AdminExport(t.Context(), p, &buf, t.TempDir()))
	rd := must(backup.NewReader(t.Context(), &buf, backup.DefaultLimits))
	defer func() { _ = rd.Close() }()
	latest := must(migrations.Latest(migrations.SQLite))
	if rep.SchemaVersion != latest || rd.Manifest.SchemaVersion != latest {
		t.Fatalf("version = %d in the report, %d in the archive, want %d", rep.SchemaVersion, rd.Manifest.SchemaVersion, latest)
	}
}
