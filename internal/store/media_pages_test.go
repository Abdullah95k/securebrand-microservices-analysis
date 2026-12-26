package store

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestPagePictures: with PagesFirst a page's own picture is marked when it is
// announced after the page's first post, or when that post comes later, and is
// claimed before every commenter's, however new those are. A commenter's never
// is, and a page's picture that waits for the budget isn't woken again.
func TestPagePictures(t *testing.T) {
	s := testStore(t)
	s.PagesFirst = true
	ctx := context.Background()
	if err := s.EnsureMonths(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	post := func(source string) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.content_items (created_at, content_id, platform, kind, source_id, text, status,
			first_seen_at, last_seen_at) VALUES (now(), $1 || ':p', 'tiktok', 'post', $1, 'x', 'visible', now(), now())`, source); err != nil {
			t.Fatal(err)
		}
	}
	announce := func(id, account, role string) {
		t.Helper()
		j := &core.MediaJob{MediaID: id, OwnerContentID: account, SourceID: account, Platform: "tiktok", Kind: "image", Role: role,
			Bucket: "b", Key: id, AckFormat: core.AckContract, DeleteAfter: time.Now().Add(72 * time.Hour)}
		if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(o MediaOrder) string {
		t.Helper()
		jobs, err := s.ClaimMediaJobs(ctx, 1, time.Minute, true, 0, o)
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) == 0 {
			return ""
		}
		return jobs[0].MediaID
	}
	pages := MediaOrder{Pages: true}

	announce("later", "tt:account:page2", "profile_picture") // before its page's first post
	announce("commenter", "tt:account:c", "profile_picture")
	if got := claim(pages); got != "" {
		t.Fatalf("%s claimed as a page's, with no page known", got)
	}
	post("tt:account:page1")
	announce("known", "tt:account:page1", "banner")
	announce("content", "tt:account:page1", "content") // its page's, but no picture of the page itself
	if got := claim(pages); got != "known" {
		t.Fatalf("claimed %q, want the picture announced after its page's post", got)
	}
	if got := claim(pages); got != "" {
		t.Fatalf("%s claimed as a page's, want none left", got)
	}

	// Page 2's picture waits its two hours; the first post moves it up.
	hold := func(id, account string, wait time.Duration) {
		t.Helper()
		if err := s.HoldMediaForAccount(ctx, id, account, wait); err != nil {
			t.Fatal(err)
		}
	}
	hold("later", "tt:account:page2", 2*time.Hour)
	hold("commenter", "tt:account:c", 2*time.Hour)
	post("tt:account:page2")
	if n, err := s.WakePageMedia(ctx, []string{"tt:account:page2", "tt:account:page1"}); err != nil || n != 1 {
		t.Fatalf("moved up %d (%v), want page 2's picture alone", n, err)
	}
	if got := claim(pages); got != "later" {
		t.Fatalf("claimed %q, want the picture whose page is known now", got)
	}

	// Put back for the budget, it waits, whatever its page posts meanwhile.
	if err := s.ReleaseMedia(ctx, "later", 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if n, err := s.WakePageMedia(ctx, []string{"tt:account:page2"}); err != nil || n != 0 {
		t.Fatalf("moved up again: %d (%v)", n, err)
	}
	if got := claim(pages); got != "" {
		t.Fatalf("%s claimed while it waits for the budget", got)
	}

	// The post came while the worker looked: due at once, and marked.
	announce("race", "tt:account:page3", "profile_picture")
	post("tt:account:page3")
	hold("race", "tt:account:page3", 2*time.Hour)
	if got := claim(pages); got != "race" {
		t.Fatalf("claimed %q, want the picture whose page was stored while it was looked at", got)
	}
	// A Facebook page is known under both forms of its ID.
	post("fb:account:7")
	announce("fb", "fb:page:7", "profile_picture")
	if got := claim(pages); got != "fb" {
		t.Fatalf("claimed %q, want Facebook's page", got)
	}

	// Off: nothing is marked or moved.
	s.PagesFirst = false
	announce("off", "tt:account:page1", "profile_picture")
	if n, err := s.WakePageMedia(ctx, []string{"tt:account:page1"}); err != nil || n != 0 {
		t.Fatalf("moved up while it is off: %d (%v)", n, err)
	}
	if got := claim(pages); got != "" {
		t.Fatalf("%s claimed as a page's while it is off", got)
	}
}
