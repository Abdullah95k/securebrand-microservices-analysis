package pipeline_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// Posts of several pages share a request on the posts' route: each is sent
// with its own page, never with another's. So are short ones, once
// grouping.post_short_chars sends them there.
func TestPostsOnTheirRouteKeepTheirPage(t *testing.T) {
	for name, text := range map[string]string{"long": strings.Repeat("خدمة جديدة ", 60), "short": "شبكتنا الأقوى"} {
		t.Run(name, func(t *testing.T) {
			e := setup(t, func(c *config.Analysis) {
				if name == "short" {
					c.Grouping.PostShortChars = 0
				}
			})
			ctx := context.Background()
			var users []string
			e.primary.Fail = func(req provider.Request) error {
				users = append(users, req.User)
				return nil
			}
			a, b := post(), post()
			a.Text, b.Text = text, text
			b.ContentID, b.SourceID, b.SourceName = "fb:post:2", "fb:page:2", "Zain Iraq"
			e.ingest(t, a, b)
			if err := e.p.SubmitBatches(ctx); err != nil {
				t.Fatal(err)
			}
			if err := e.p.PollBatches(ctx); err != nil {
				t.Fatal(err)
			}
			if len(users) != 1 {
				t.Fatalf("%d requests, want both posts in one", len(users))
			}
			for _, want := range []string{`"page":"Asiacell Iraq","page_hints":[{"id":"asiacell"`, `"page":"Zain Iraq","page_hints":[{"id":"zain`} {
				if !strings.Contains(users[0], want) {
					t.Errorf("request lacks %s:\n%s", want, users[0])
				}
			}
			if strings.Contains(users[0], "<context>") {
				t.Errorf("one page named for both:\n%s", users[0])
			}
		})
	}
}

// A video that first comes with its title alone, then with its description,
// changes routes while it waits: it is read once, on the route of its text,
// and keeps its place in the line.
func TestPostThatChangesRoutesIsReadOnce(t *testing.T) {
	e := setup(t, nil)
	ctx := context.Background()
	a := post()
	a.Text = "عنوان الفيديو"
	e.ingest(t, a)
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE content_id = $1 AND route = 'comment'`, a.ContentID); n != 1 {
		t.Fatalf("the title waits %d times on the comments' route, want once", n)
	}
	if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET priority = 0`); err != nil {
		t.Fatal(err)
	}
	b := *a
	b.Text = a.Text + "\n" + strings.Repeat("وصف الفيديو ", 60)
	b.Version, b.ObservedAt = 2, b.ObservedAt.Add(time.Minute)
	e.ingest(t, &b)
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE content_id = $1`, a.ContentID); n != 1 {
		t.Fatalf("waits %d times, want once", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE route = 'post' AND priority = 0`); n != 1 {
		t.Fatal("not on the posts' route, or it lost its place")
	}
	if err := e.p.SubmitBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.p.PollBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analyses WHERE content_id = $1`, a.ContentID); n != 1 {
		t.Fatalf("read %d times, want once", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue`); n != 0 {
		t.Fatalf("%d entries left", n)
	}
}
