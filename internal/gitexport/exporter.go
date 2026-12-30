// Package gitexport copies the current published skills into a git repository,
// one way, in the folders <tenant>/<skill>.
package gitexport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/damnedmaker/any-skills/internal/config"
	"github.com/damnedmaker/any-skills/internal/engine"
	"github.com/damnedmaker/any-skills/internal/skills"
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

	// done maps a folder to the fingerprint of the skill as the repository was
	// last brought up to date with it, conflicts are those of the folders that
	// were left alone then.
	done      map[string]plumbing.Hash
	conflicts []string

	mu          sync.Mutex
	lastSuccess time.Time
	backlog     int
}

// unreadable stands for the tree or fingerprint of a skill that cannot be
// exported now: what the repository holds of it stays.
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

// published is one skill as a pass found it.
type published struct {
	ref engine.VersionRef
	doc skills.SkillDoc
}

// Pass fingerprints every current published skill and, when one differs from
// what the repository was last brought up to date with, reads their files,
// commits and pushes them.
func (x *Exporter) Pass(ctx context.Context) error {
	refs, err := x.Engine.CurrentVersions(ctx)
	if err != nil {
		return fmt.Errorf("list the published skills: %w", err)
	}
	seen := make(map[string]plumbing.Hash, len(refs))
	found := make(map[string]published, len(refs))
	leftOut := func(dir string, err error) {
		seen[dir] = unreadable
		x.Log.Warn("git export left a skill out", "folder", dir, "err", err)
	}
	for _, r := range refs {
		dir := string(r.Tenant) + "/" + r.Skill
		if !validDir(dir) {
			leftOut(dir, errors.New("not a valid folder name"))
			continue
		}
		doc, fp, err := x.fingerprint(ctx, r)
		if ctx.Err() != nil {
			break // stopping: what fails now is not the skill's fault
		}
		if err != nil {
			leftOut(dir, err)
			continue
		}
		seen[dir], found[dir] = fp, published{r, doc}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	x.record(seen, false)
	if x.done == nil || !maps.Equal(seen, x.done) {
		// before the files are read for nothing
		if x.Remote.busy() {
			return errTimeout
		}
		st := memory.NewStorage()
		want := maps.Clone(seen)
		for dir, p := range found {
			want[dir], err = x.skillTree(ctx, st, p)
			if ctx.Err() != nil {
				break
			}
			if err != nil {
				leftOut(dir, err)
				want[dir] = unreadable
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		synced, conflicts, err := x.Remote.sync(ctx, st, want)
		if err != nil {
			return err
		}
		done := make(map[string]plumbing.Hash, len(seen))
		for dir, tree := range synced {
			// a skill that could not be read is not up to date, so it is tried again
			if tree != unreadable {
				done[dir] = seen[dir]
			} else {
				done[dir] = unreadable
			}
		}
		for _, dir := range conflicts {
			done[dir] = seen[dir]
		}
		if !slices.Equal(conflicts, x.conflicts) {
			for _, dir := range conflicts {
				x.Log.Warn("git export left a skill out: the repository has a folder of that name that the export did not make", "folder", dir)
			}
		}
		x.done, x.conflicts = done, conflicts
	}
	x.record(seen, true)
	return nil
}

func (x *Exporter) record(want map[string]plumbing.Hash, success bool) {
	n := 0
	for dir, h := range want {
		if got, ok := x.done[dir]; !ok || got != h || h == unreadable || slices.Contains(x.conflicts, dir) {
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

func principal(r engine.VersionRef) skills.Principal {
	return skills.Principal{Subject: "exporter", TenantID: r.Tenant, AllGroups: true}
}

// fingerprint reads a published version without the content of its files and
// hashes what its folder is made of: the text and the path, hash and mode of
// each file.
func (x *Exporter) fingerprint(ctx context.Context, r engine.VersionRef) (skills.SkillDoc, plumbing.Hash, error) {
	doc, err := x.Engine.GetSkill(ctx, principal(r), r.Skill, r.Version)
	if err != nil {
		return doc, unreadable, err
	}
	for _, fi := range doc.Files {
		if !validPath(fi.Path) {
			return doc, unreadable, fmt.Errorf("file path %q is not allowed in the repository", fi.Path)
		}
	}
	b, err := json.Marshal([]any{doc.Markdown, doc.Files})
	return doc, plumbing.ComputeHash(plumbing.BlobObject, b), err
}

// skillTree stores the files of a published version and returns their tree.
func (x *Exporter) skillTree(ctx context.Context, st *memory.Storage, p published) (plumbing.Hash, error) {
	root := folder{}
	if err := root.add(st, "SKILL.md", []byte(p.doc.Markdown), false); err != nil {
		return unreadable, err
	}
	for _, fi := range p.doc.Files {
		f, err := x.Engine.GetFile(ctx, principal(p.ref), p.ref.Skill, fi.Path, p.ref.Version)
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
// Like a file path, it must not hold a name Windows keeps for a device.
func validDir(dir string) bool {
	tenant, skill, ok := strings.Cut(dir, "/")
	return ok && config.CheckTenant(tenant) == nil && skills.ValidName(skill) && skills.ExportPathOK(dir)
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
