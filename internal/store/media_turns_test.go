package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestMediaTurns: every platform comes first once in a round, then the
// accounts' own pictures once, a different platform's each round; and every
// turn names every group, so none is left waiting while there is time.
func TestMediaTurns(t *testing.T) {
	platforms := []string{"facebook", "tiktok", "youtube"}
	var first []string
	for n := range uint64(8) {
		turns := MediaTurns(platforms, n)
		if len(turns) != 6 {
			t.Fatalf("turn %d has %d groups, want all 6", n, len(turns))
		}
		seen := map[MediaTurn]bool{}
		for _, x := range turns {
			seen[x] = true
		}
		if len(seen) != 6 {
			t.Fatalf("turn %d names a group twice: %v", n, turns)
		}
		name := turns[0].Platform
		if turns[0].Own {
			name += " (own)"
		}
		first = append(first, name)
	}
	want := []string{"facebook", "tiktok", "youtube", "facebook (own)", "facebook", "tiktok", "youtube", "tiktok (own)"}
	if !slices.Equal(first, want) {
		t.Fatalf("first in turn %v, want %v", first, want)
	}
	if got := MediaTurns(nil, 3); got != nil {
		t.Fatalf("no platform: %v", got)
	}
}

// TestClaimMediaTurns: a claim of new files takes the newest file of the
// first group in turn that has one, whatever is newer elsewhere, and leaves
// alone what isn't due.
func TestClaimMediaTurns(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if p, err := s.MediaPlatforms(ctx); err != nil || len(p) != 0 {
		t.Fatalf("platforms of an empty queue: %v (%v)", p, err)
	}
	add := func(id, platform, role string, ago time.Duration) {
		t.Helper()
		j := &core.MediaJob{MediaID: id, Platform: platform, Kind: "photo", Role: role, Bucket: "b", Key: id, AckFormat: "fb",
			DeleteAfter: time.Now().Add(48 * time.Hour)}
		if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET received_at = now() - make_interval(secs => $2) WHERE media_id = $1`,
			id, ago.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 { // the newest of all: commenters' pictures on Facebook
		add(fmt.Sprintf("own%d", i), "facebook", "profile_picture", time.Duration(i+1)*time.Second)
	}
	add("fb1", "facebook", "content", time.Minute)
	add("fb2", "facebook", "content", 2*time.Minute)
	add("fb3", "facebook", "", 3*time.Minute)
	add("tt1", "tiktok", "content", time.Hour)
	add("tt2", "tiktok", "content", 2*time.Hour)
	add("yt-old", "youtube", "content", 20*time.Hour) // outside the window
	platforms, err := s.MediaPlatforms(ctx)
	if err != nil || !slices.Equal(platforms, []string{"facebook", "tiktok", "youtube"}) {
		t.Fatalf("platforms %v (%v)", platforms, err)
	}
	var got []string
	for n := range uint64(10) {
		jobs, err := s.ClaimMediaJobs(ctx, 1, time.Minute, false, 0, MediaOrder{Newest: 6 * time.Hour, Turns: MediaTurns(platforms, n)})
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claim %d: %d jobs (%v)", n+1, len(jobs), err)
		}
		got = append(got, jobs[0].MediaID)
	}
	// Facebook, TikTok, YouTube (none new: the next, Facebook), own; then
	// the same again, and what is left once the others are done.
	want := []string{"fb1", "tt1", "fb2", "own0", "fb3", "tt2", "own1", "own2", "own3", "own4"}
	if !slices.Equal(got, want) {
		t.Fatalf("claimed %v, want %v", got, want)
	}
	if jobs, err := s.ClaimMediaJobs(ctx, 1, time.Minute, false, 0, MediaOrder{Newest: 6 * time.Hour, Turns: MediaTurns(platforms, 0)}); err != nil || len(jobs) != 0 {
		t.Fatalf("nothing new is left, got %v (%v)", jobs, err)
	}
}
