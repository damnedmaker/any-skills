package web_test

import (
	"strings"
	"testing"
)

func TestHomeListsWaitingDraftsForWriters(t *testing.T) {
	s := newSite(t)
	s.category("w", "git")
	s.mk("w", "waits", "git", "# Waits\n")
	resp, body := s.as("w").get("/")
	wantStatus(t, resp, body, 200)
	if !strings.Contains(body, "Drafts waiting to be published") || !strings.Contains(body, `href="/skills/waits/changes"`) {
		t.Errorf("the waiting draft is not listed: %s", body)
	}
	resp, body = s.as("r").get("/")
	wantStatus(t, resp, body, 200)
	lacks(t, body, "Drafts waiting", "waits")
}
