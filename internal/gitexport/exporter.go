// Package gitexport copies the current published skills into a git repository,
// one way, in the folders <tenant>/<skill>.
package gitexport

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/szymonrychu/any-skills/internal/config"
	"github.com/szymonrychu/any-skills/internal/engine"
	"github.com/szymonrychu/any-skills/internal/skills"
)

// Source is what the exporter reads; *engine.Engine is one.
type Source interface {
	CurrentVersions(ctx context.Context) ([]engine.VersionRef, error)
	GetSkill(ctx context.Context, p skills.Principal, name string, version int) (skills.SkillDoc, error)
	GetFile(ctx context.Context, p skills.Principal, name, path string, version int) (skills.File, error)
}

// Exporter makes the branch hold the current published version of every skill.
type Exporter struct {
	Engine   Source
	Remote   Remote
	Interval time.Duration
	Log      *slog.Logger

	done map[string]plumbing.Hash // folder to tree as last seen in the repository

	mu          sync.Mutex
	lastSuccess time.Time
	backlog     int
}

// unreadable stands for the tree of a skill that cannot be exported now: what
// the repository holds of it stays.
var unreadable plumbing.Hash

// Run passes now and then every Interval until ctx ends.
func (x *Exporter) Run(ctx context.Context) {
	tick := time.NewTicker(x.Interval)
	defer tick.Stop()
	for {
		if err := x.Pass(ctx); err != nil && ctx.Err() == nil {
			x.Log.Error("git export pass failed, the next pass tries again", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Pass builds the folder of every current published skill and, when one differs
// from what the repository was last seen to hold, commits and pushes them.
func (x *Exporter) Pass(ctx context.Context) error {
	refs, err := x.Engine.CurrentVersions(ctx)
	if err != nil {
		return fmt.Errorf("list the published skills: %w", err)
	}
	st := memory.NewStorage()
	want := make(map[string]plumbing.Hash, len(refs))
	for _, r := range refs {
		dir := string(r.Tenant) + "/" + r.Skill
		if !validDir(dir) {
			x.Log.Warn("git export left a skill out", "tenant", r.Tenant, "skill", r.Skill, "err", "not a valid folder name")
			continue
		}
		if want[dir], err = x.skillTree(ctx, st, r); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			want[dir] = unreadable
			x.Log.Warn("git export left a skill out", "tenant", r.Tenant, "skill", r.Skill, "err", err)
		}
	}
	x.record(want, false)
	if x.done == nil || !maps.Equal(want, x.done) {
		done, conflicts, err := x.Remote.sync(ctx, st, want)
		if err != nil {
			return err
		}
		for _, dir := range conflicts {
			x.Log.Warn("git export left a skill out: the repository has a folder of that name that the export did not make", "folder", dir)
		}
		x.done = done
	}
	x.record(want, true)
	return nil
}

func (x *Exporter) record(want map[string]plumbing.Hash, success bool) {
	n := 0
	for dir, h := range want {
		if got, ok := x.done[dir]; !ok || got != h || h == unreadable {
			n++
		}
	}
	for dir := range x.done {
		if _, ok := want[dir]; !ok {
			n++
		}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.backlog = n
	if success {
		x.lastSuccess = time.Now()
	}
}

// ServeHTTP answers with the metrics of the export in the Prometheus text format.
func (x *Exporter) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	x.mu.Lock()
	last, backlog := int64(0), x.backlog
	if !x.lastSuccess.IsZero() {
		last = x.lastSuccess.Unix()
	}
	x.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = fmt.Fprintf(w, `# HELP any_skills_git_export_last_success_timestamp_seconds When a pass of the git export last ended without an error, 0 for never since the start.
# TYPE any_skills_git_export_last_success_timestamp_seconds gauge
any_skills_git_export_last_success_timestamp_seconds %d
# HELP any_skills_git_export_backlog_skills Skills whose published, changed or deleted state is not in the git repository yet.
# TYPE any_skills_git_export_backlog_skills gauge
any_skills_git_export_backlog_skills %d
`, last, backlog)
}

// skillTree stores the files of a published version and returns their tree.
func (x *Exporter) skillTree(ctx context.Context, st *memory.Storage, r engine.VersionRef) (plumbing.Hash, error) {
	p := skills.Principal{Subject: "exporter", TenantID: r.Tenant, AllGroups: true}
	doc, err := x.Engine.GetSkill(ctx, p, r.Skill, r.Version)
	if err != nil {
		return unreadable, err
	}
	root := folder{}
	if err := root.add(st, "SKILL.md", []byte(doc.Markdown), false); err != nil {
		return unreadable, err
	}
	for _, fi := range doc.Files {
		f, err := x.Engine.GetFile(ctx, p, r.Skill, fi.Path, r.Version)
		if err != nil {
			return unreadable, err
		}
		if err := root.add(st, fi.Path, f.Content, fi.Executable); err != nil {
			return unreadable, err
		}
	}
	return root.write(st)
}

// validDir reports whether dir is a <tenant>/<skill> folder the export may own.
func validDir(dir string) bool {
	tenant, skill, ok := strings.Cut(dir, "/")
	return ok && config.CheckTenant(tenant) == nil && skills.ValidName(skill)
}

// validPath reports whether p may be written: a safe relative path without a
// name that git hosts refuse or that means something to git itself.
func validPath(p string) bool {
	for seg := range strings.SplitSeq(strings.ToLower(p), "/") {
		if seg == ".git" || seg == ".gitmodules" || strings.HasPrefix(seg, "git~") || strings.HasPrefix(seg, "gitmod~") {
			return false
		}
	}
	return skills.ExportPathOK(p)
}

// folder is a tree being built: a name to a plumbing.Hash with a mode, or to a folder.
type folder map[string]any

type blob struct {
	hash plumbing.Hash
	mode filemode.FileMode
}

func (f folder) add(st *memory.Storage, path string, content []byte, executable bool) error {
	if !validPath(path) {
		return fmt.Errorf("file path %q is not allowed in the repository", path)
	}
	h, err := writeBlob(st, content)
	if err != nil {
		return err
	}
	parts := strings.Split(path, "/")
	for _, dir := range parts[:len(parts)-1] {
		if f[dir] == nil {
			f[dir] = folder{}
		}
		sub, ok := f[dir].(folder)
		if !ok {
			return fmt.Errorf("file path %q runs through a file", path)
		}
		f = sub
	}
	name := parts[len(parts)-1]
	if f[name] != nil {
		return fmt.Errorf("file path %q is taken", path)
	}
	mode := filemode.Regular
	if executable {
		mode = filemode.Executable
	}
	f[name] = blob{h, mode}
	return nil
}

func (f folder) write(st *memory.Storage) (plumbing.Hash, error) {
	t := entries{}
	for name, v := range f {
		switch v := v.(type) {
		case blob:
			t.set(name, v.mode, v.hash)
		case folder:
			h, err := v.write(st)
			if err != nil {
				return unreadable, err
			}
			t.set(name, filemode.Dir, h)
		}
	}
	return t.write(st)
}

func writeBlob(st *memory.Storage, content []byte) (plumbing.Hash, error) {
	o := st.NewEncodedObject()
	o.SetType(plumbing.BlobObject)
	w, err := o.Writer()
	if err != nil {
		return unreadable, err
	}
	if _, err := w.Write(content); err != nil {
		return unreadable, err
	}
	return st.SetEncodedObject(o)
}
