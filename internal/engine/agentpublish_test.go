package engine_test

import (
	"strings"
	"testing"

	"github.com/szymonrychu/any-skills/internal/config"
	"github.com/szymonrychu/any-skills/internal/skills"
)

// soloAgents lets agents in group solo publish.
func soloAgents(c *config.Config) { c.Auth.AgentPublishGroup = "solo" }

func TestAgentPublishesOnlyInThePublishGroup(t *testing.T) {
	const md = "# One\n\nText.\n"
	agent := func(groups ...string) skills.Principal {
		p := who(tenantA, groups...)
		p.AgentClient = true
		return p
	}
	for _, tc := range []struct {
		name, setting string
		who           skills.Principal
		may           bool
	}{
		{"person", "solo", writer(), true},
		{"person, setting off", "", writer(), true},
		{"selected agent", "solo", agent("w", "solo"), true},
		{"other agent", "solo", agent("w"), false},
		{"admin agent outside the group", "solo", agent("w", "adm"), false},
		{"setting off", "", agent("w", "solo", ""), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer guard(t)
			e := newEngine(t, func(c *config.Config) {
				c.Auth.AgentPublishGroup = tc.setting
				c.Import.AgentRepos = []string{"*"}
			})
			f, _ := fakeRepo(t)
			useGitHub(e, f)
			ctx := t.Context()
			must(e.CreateCategory(ctx, writer(), "git"))
			check := func(what, name string, err error) {
				t.Helper()
				if tc.may {
					ok(t, err)
				} else if text := refusal(t, err, skills.ErrForbidden); !strings.Contains(text, name+" is not published; it waits as a draft (draft_rev 1)") {
					t.Errorf("%s: refusal %q", what, text)
				}
				d := must(e.GetDraft(ctx, writer(), name))
				if (d.Version > 0) != tc.may {
					t.Errorf("%s: version %d, may publish %v", what, d.Version, tc.may)
				}
				if got := string(must(e.DraftFile(ctx, writer(), name, "SKILL.md")).Content); !strings.Contains(got, "Text.") {
					t.Errorf("%s: the draft lost its text: %q", what, got)
				}
			}
			_, err := e.PutSkill(ctx, tc.who, skills.PutInput{Name: "put", Category: "git", Description: "d", Markdown: md})
			check("put", "put", err)

			d := mk(t, e, "drafted", "git", md)
			_, err = e.Publish(ctx, tc.who, "drafted", skills.PublishInput{DraftRev: d.DraftRev})
			check("publish", "drafted", err)

			r := must(e.RepoImport(ctx, tc.who, skills.RepoImportInput{Repo: repo, Version: "v1", SHA: shaV1, Category: "git", Skills: picks("skills/eng/beta"), Publish: true}))
			res := resultOf(t, r, "skills/eng/beta")
			if res.Result != "imported" || (res.Version > 0) != tc.may || strings.Contains(res.Reason, "auth.agent_publish_group") == tc.may {
				t.Errorf("import = %+v", res)
			}
		})
	}
}

// Nothing waits when the draft is what is already published, so an agent that
// may not publish gets the published version and no draft is left listed.
func TestAgentRepeatingThePublishedSkillIsNotRefused(t *testing.T) {
	const md = "# One\n\nText.\n"
	e := newEngine(t, func(c *config.Config) { c.Import.AgentRepos = []string{"*"} })
	f, _ := fakeRepo(t)
	useGitHub(e, f)
	ctx := t.Context()
	agent := who(tenantA, "w")
	agent.AgentClient = true
	must(e.CreateCategory(ctx, writer(), "git"))
	put := skills.PutInput{Name: "put", Category: "git", Description: "d", Markdown: md}
	must(e.PutSkill(ctx, writer(), put))
	imp := skills.RepoImportInput{Repo: repo, Version: "v1", SHA: shaV1, Category: "git", Skills: picks("skills/eng/beta"), Publish: true}
	must(e.RepoImport(ctx, writer(), imp))

	published := func(name string) {
		t.Helper()
		d := must(e.GetDraft(ctx, writer(), name))
		if d.Version != 1 || d.Changed {
			t.Errorf("%s: version %d, changed %v", name, d.Version, d.Changed)
		}
	}
	put.DraftRev = must(e.GetDraft(ctx, writer(), "put")).DraftRev
	if v := must(e.PutSkill(ctx, agent, put)); v.Version != 1 {
		t.Errorf("put = %+v", v)
	}
	published("put")
	d := must(e.GetDraft(ctx, writer(), "put"))
	if v := must(e.Publish(ctx, agent, "put", skills.PublishInput{DraftRev: d.DraftRev})); v.Version != 1 {
		t.Errorf("publish = %+v", v)
	}
	r := must(e.RepoImport(ctx, agent, imp))
	if res := resultOf(t, r, "skills/eng/beta"); res.Version != 1 || res.Reason != "" {
		t.Errorf("import = %+v", res)
	}
	published("beta")
}

// A restored version is a draft like any other, so it does not publish either.
func TestRestoreByAnAgentWaitsForAPerson(t *testing.T) {
	e := newEngine(t)
	ctx := t.Context()
	mk(t, e, "one", "git", "# One\n\nFirst.\n")
	publish(t, e, writer(), "one", 1)
	ok(t, fill(e, writer(), "one", "# One\n\nSecond.\n"))
	publish(t, e, writer(), "one", 2)
	agent := who(tenantA, "w")
	agent.AgentClient = true
	d := must(e.Restore(ctx, agent, "one", 1, must(e.GetDraft(ctx, agent, "one")).DraftRev))
	_, err := e.Publish(ctx, agent, "one", skills.PublishInput{DraftRev: d.DraftRev})
	refusal(t, err, skills.ErrForbidden)
	if got := must(e.GetSkill(ctx, reader(), "one", 0)); got.Version != 2 {
		t.Errorf("version = %d, want 2", got.Version)
	}
}
