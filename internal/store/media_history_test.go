package store

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestMediaDeadlines: the files near their deadline and those deleted before
// their analysis are counted by whose they are and by how old it was, also
// before the worker has looked at them.
func TestMediaDeadlines(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	const day = 24 * time.Hour
	plan := func(*core.Item) Plan {
		return Plan{Route: core.RoutePost, Lane: core.LaneBatch, Priority: core.PriorityNormal}
	}
	for id, age := range map[string]time.Duration{"fb:post:new": 3 * day, "fb:post:old": 30 * day, "fb:comment:old": 30 * day} {
		kind := core.KindPost
		if id == "fb:comment:old" {
			kind = core.KindComment
		}
		if _, err := s.Ingest(ctx, []*core.Item{{ContentID: id, Platform: "facebook", Kind: kind, SourceID: "fb:account:1", ThreadID: "fb:post:old",
			CreatedAt: now.Add(-age), ObservedAt: now, Text: "synthetic", Status: core.StatusVisible, Version: 1}}, plan); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []struct{ id, owner, set string }{
		{"new", "fb:post:new", "received_at = now() - interval '66 hours', delete_after = now() + interval '6 hours'"},
		{"old", "fb:post:old", "received_at = now() - interval '66 hours', delete_after = now() + interval '6 hours'"},
		{"past", "fb:post:old", "received_at = now() - interval '73 hours', delete_after = now() - interval '1 hour'"},
		{"marked", "fb:post:none", "history = true, delete_after = now() + interval '1 hour'"},
		{"unknown", "fb:comment:none", "delete_after = now() + interval '1 hour'"},
		{"own", "fb:page:1", "delete_after = now() + interval '1 hour'"},
		{"commenter", "fb:account:2", "role = 'profile_picture', delete_after = now() + interval '1 hour'"},
		{"page", "fb:account:1", "role = 'profile_picture', page = true, delete_after = now() + interval '1 hour'"},
		{"later", "fb:post:new", "delete_after = now() + interval '13 hours'"},
		{"gone", "fb:comment:old", "state = 'gone', done_at = now(), delete_after = now() - interval '1 hour'"},
		{"failed", "fb:post:new", "received_at = now() - interval '73 hours', state = 'failed', done_at = now(), last_error = 'media: object not found'"},
		{"other", "fb:post:new", "state = 'failed', done_at = now(), last_error = 'media: undecodable image'"},
		{"before", "fb:post:new", "state = 'gone', done_at = now() - interval '2 days'"},
	} {
		if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{{MediaID: f.id, OwnerContentID: f.owner, Platform: "facebook", Kind: "photo",
			Bucket: "b", Key: f.id, AckFormat: core.AckFB}}, "analysis"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET `+f.set+` WHERE media_id = $1`, f.id); err != nil {
			t.Fatal(err)
		}
	}
	due, lost, err := s.MediaDeadlines(ctx, now.Add(-day), 72*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if want := (MediaAges{"new posts": 1, "old posts": 3, "comments, date not known": 1, "accounts and others": 3}); !maps.Equal(due["facebook"], want) {
		t.Errorf("due: %v, want %v", due["facebook"], want)
	}
	if want := (MediaAges{"old comments": 1, "new posts": 1}); !maps.Equal(lost["facebook"], want) {
		t.Errorf("deleted first: %v, want %v", lost["facebook"], want)
	}
	if got, err := s.TTLAtRisk(ctx, 6*time.Hour+time.Minute); err != nil || got != (MediaAtRisk{All: 8, New: 6, Accounts: 1}) {
		t.Errorf("at risk: %+v (%v), want 8, of them 6 meant to be read and 1 commenter's picture", got, err)
	}
}
