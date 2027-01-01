package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestMediaTurns: every platform comes first once in a round, and every turn
// names every platform, so none is left waiting while there is time.
func TestMediaTurns(t *testing.T) {
	platforms := []string{"facebook", "tiktok", "youtube"}
	for _, own := range []bool{false, true} {
		for n, want := range [][]string{{"facebook", "tiktok", "youtube"}, {"tiktok", "youtube", "facebook"}, {"youtube", "facebook", "tiktok"},
			{"facebook", "tiktok", "youtube"}} {
			var got []string
			for _, x := range MediaTurns(platforms, uint64(n), own) {
				if x.Own != own {
					t.Fatalf("turn %d: %v, want own %v", n, x, own)
				}
				got = append(got, x.Platform)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("turn %d: %v, want %v", n, got, want)
			}
		}
	}
	if got := MediaTurns(nil, 3, false); got != nil {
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
		jobs, err := s.ClaimMediaJobs(ctx, 1, time.Minute, false, 0, MediaOrder{Newest: 6 * time.Hour, Turns: MediaTurns(platforms, n, n >= 5)})
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claim %d: %d jobs (%v)", n+1, len(jobs), err)
		}
		got = append(got, jobs[0].MediaID)
	}
	// Facebook, TikTok, YouTube (none new: the next, Facebook), and the same
	// again; the accounts' own pictures only when asked for.
	want := []string{"fb1", "tt1", "fb2", "fb3", "tt2", "own0", "own1", "own2", "own3", "own4"}
	if !slices.Equal(got, want) {
		t.Fatalf("claimed %v, want %v", got, want)
	}
	if jobs, err := s.ClaimMediaJobs(ctx, 1, time.Minute, false, 0, MediaOrder{Newest: 6 * time.Hour, Turns: MediaTurns(platforms, 0, false)}); err != nil || len(jobs) != 0 {
		t.Fatalf("nothing new is left, got %v (%v)", jobs, err)
	}
}

// TestClaimWhoseMedia: a claim by deadline takes the files of posts and
// comments or the accounts' own pictures, each through its own index: a
// million commenters' pictures due earlier aren't read for a post's file.
func TestClaimWhoseMedia(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	for id, f := range map[string]struct {
		role    string
		left    time.Duration
		history bool
	}{
		"avatar":  {"profile_picture", time.Hour, false},
		"banner":  {"banner", 2 * time.Hour, false},
		"post":    {"content", 30 * time.Hour, false},
		"no role": {"", 20 * time.Hour, false},
		"old":     {"content", 3 * time.Hour, true},
	} {
		j := &core.MediaJob{MediaID: id, Platform: "facebook", Kind: "photo", Role: f.role, Bucket: "b", Key: id, AckFormat: "fb",
			DeleteAfter: time.Now().Add(f.left)}
		if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET history = $2 WHERE media_id = $1`, id, f.history); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		order MediaOrder
		want  []string
	}{
		{MediaOrder{Files: NewFiles, Whose: PostFiles}, []string{"no role", "post"}},
		{MediaOrder{Files: OldFiles, Whose: PostFiles}, []string{"old"}},
		{MediaOrder{Whose: AccountPictures}, []string{"avatar", "banner"}},
	} {
		var got []string
		for {
			jobs, err := s.ClaimMediaJobs(ctx, 1, time.Minute, false, 0, c.order)
			if err != nil {
				t.Fatal(err)
			}
			if len(jobs) == 0 {
				break
			}
			got = append(got, jobs[0].MediaID)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%+v: claimed %v, want %v", c.order, got, c.want)
		}
	}

	// Many commenters' pictures due before every post's file, as in
	// production: only then does the choice of index matter.
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.media_jobs (media_id, platform, kind, role, bucket, key, ack_format, state, delete_after, history)
		SELECT 'many-' || n, 'facebook', 'photo', CASE WHEN n % 50 = 0 THEN 'content' ELSE 'profile_picture' END, 'b', 'many-' || n, 'fb', 'pending',
			now() + make_interval(hours => CASE WHEN n % 50 = 0 THEN 60 ELSE 10 END, secs => n), n % 100 = 0
		FROM generate_series(1, 20000) n`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `ANALYZE analysis.media_jobs`); err != nil {
		t.Fatal(err)
	}
	plan := func(where string) string {
		t.Helper()
		var out []string
		err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `EXPLAIN SELECT media_id FROM analysis.media_jobs WHERE state = 'pending' AND not_before <= now() AND `+where+`
				ORDER BY delete_after NULLS LAST, received_at LIMIT 1 FOR UPDATE SKIP LOCKED`)
			if err != nil {
				return err
			}
			out, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(out, "\n")
	}
	for where, index := range map[string]string{
		"NOT history AND " + mediaOwn + " = 0": "media_jobs_posts_due_idx",
		"history AND " + mediaOwn + " = 0":     "media_jobs_posts_due_idx",
		mediaOwn + " = 1":                      "media_jobs_accounts_due_idx",
	} {
		// In the index's order: one file is read, not all of them sorted.
		if p := plan(where); !strings.Contains(p, "Index Scan using "+index) || !strings.Contains(p, "Presorted Key: delete_after") {
			t.Errorf("%s:\n%s\nwant %s in its order", where, p, index)
		}
	}
}
