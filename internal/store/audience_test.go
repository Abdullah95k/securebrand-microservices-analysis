package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

func audienceStore(t *testing.T) *Store {
	t.Helper()
	s := testStore(t)
	s.AudienceEdges, s.AudienceKeepDays = true, 60
	s.CommentShare = 1e-9 // none in the sample: the network counts them all the same
	return s
}

func audienceComment(id, source, author string, at time.Time) *core.Item {
	return &core.Item{ContentID: id, Platform: "tiktok", Kind: core.KindComment, SourceID: source, ThreadID: "tt:post:1",
		ParentID: "tt:post:1", AuthorID: author, AuthorKey: []byte(author), CreatedAt: at, ObservedAt: at, Text: "حلو " + id,
		Status: core.StatusVisible, Version: 1}
}

// audienceRows reads the network's rows as "owner>commenter@day".
func audienceRows(t *testing.T, s *Store) map[string]int {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `SELECT o.account_id || '>' || a.account_id || '@' || c.day::text
		FROM analysis.audience_comments c JOIN analysis.account_numbers o ON o.num = c.owner JOIN analysis.account_numbers a ON a.num = c.commenter`)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, k := range keys {
		out[k]++
	}
	return out
}

// TestAudienceEdges: every comment record, read or not, adds one row on
// the day it was published; a comment read again counts once; a post, the
// account's own comment, a hidden author, an erased account's replacement
// and a deleted comment add none; one published before keep_days is old.
func TestAudienceEdges(t *testing.T) {
	s := audienceStore(t)
	ctx := context.Background()
	const page, other = "tt:account:9", "tt:account:8"
	// 01:30 yesterday in Iraq: the day before in UTC. The row takes the
	// Iraq day.
	now := time.Now().In(s.Loc)
	at := time.Date(now.Year(), now.Month(), now.Day(), 1, 30, 0, 0, s.Loc).AddDate(0, 0, -1)
	day := at.In(s.Loc).Format(time.DateOnly)
	if day == at.UTC().Format(time.DateOnly) {
		t.Fatal("the test's time should fall on another day in UTC")
	}
	reply := audienceComment("tt:comment:2", page, "tt:account:2", at)
	reply.Kind, reply.Depth = core.KindReply, 1
	post := &core.Item{ContentID: "tt:post:1", Platform: "tiktok", Kind: core.KindPost, SourceID: page, AuthorID: page,
		AuthorKey: []byte(page), CreatedAt: at, ObservedAt: at, Text: "منشور", Status: core.StatusVisible, Version: 1}
	hidden := audienceComment("tt:comment:5", page, "", at)
	hidden.AuthorKey = nil
	deleted := audienceComment("tt:comment:7", page, "tt:account:7", at)
	deleted.Status = core.StatusDeleted
	items := []*core.Item{
		post,
		audienceComment("tt:comment:1", page, "tt:account:1", at),
		reply,
		audienceComment("tt:comment:3", page, page, at), // the account's own
		audienceComment("tt:comment:4", page, "tt:account:erased:r1", at),
		hidden,
		audienceComment("tt:comment:6", other, "tt:account:1", at),
		deleted,
		audienceComment("tt:comment:8", page, "tt:account:1", time.Now().AddDate(0, 0, -70)),
	}
	st, err := s.Ingest(ctx, items, plan)
	if err != nil {
		t.Fatal(err)
	}
	if st.Audience != (AudienceStats{Counted: 3, Old: 1}) {
		t.Fatalf("stats %+v", st.Audience)
	}
	// The first rows set when the network started; it never changes after.
	var since time.Time
	if err := s.DB.QueryRow(ctx, `SELECT since FROM analysis.audience_since`).Scan(&since); err != nil ||
		time.Since(since) > time.Minute {
		t.Fatalf("since %v %v", since, err)
	}
	want := map[string]int{page + ">tt:account:1@" + day: 1, page + ">tt:account:2@" + day: 1, other + ">tt:account:1@" + day: 1}
	if got := audienceRows(t, s); len(got) != len(want) || got[page+">tt:account:1@"+day] != 1 || got[page+">tt:account:2@"+day] != 1 ||
		got[other+">tt:account:1@"+day] != 1 {
		t.Fatalf("rows %v, want %v", got, want)
	}
	// Read again, a newer reading of one of them, and a new comment.
	again := audienceComment("tt:comment:1", page, "tt:account:1", at)
	again.Version = 2
	st, err = s.Ingest(ctx, []*core.Item{again, audienceComment("tt:comment:9", page, "tt:account:1", at)}, plan)
	if err != nil {
		t.Fatal(err)
	}
	if st.Audience != (AudienceStats{Counted: 1, Repeated: 1}) {
		t.Fatalf("again: %+v", st.Audience)
	}
	if got := audienceRows(t, s); got[page+">tt:account:1@"+day] != 2 {
		t.Fatalf("rows after again %v", got)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.account_numbers`); n != 4 {
		t.Fatalf("%d accounts numbered, want 4", n)
	}
	var again2 time.Time
	if err := s.DB.QueryRow(ctx, `SELECT since FROM analysis.audience_since`).Scan(&again2); err != nil || !again2.Equal(since) {
		t.Fatalf("since moved: %v, was %v (%v)", again2, since, err)
	}
	// Off: nothing is added.
	s.AudienceEdges = false
	if st, err := s.Ingest(ctx, []*core.Item{audienceComment("tt:comment:10", page, "tt:account:1", at)}, plan); err != nil ||
		st.Audience != (AudienceStats{}) {
		t.Fatalf("off: %+v %v", st.Audience, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.audience_comments`); n != 4 {
		t.Fatalf("%d rows with the network off, want 4", n)
	}
}

// TestAudienceRollup: rows older than keep_days move into the monthly
// totals, a batch at a time; a comment read again after its row moved is
// old, not counted twice. The sizes are measured.
func TestAudienceRollup(t *testing.T) {
	s := audienceStore(t)
	ctx := context.Background()
	old := time.Now().AddDate(0, 0, -40)
	var items []*core.Item
	for i, a := range []string{"tt:account:1", "tt:account:1", "tt:account:2"} {
		items = append(items, audienceComment("tt:comment:"+string(rune('a'+i)), "tt:account:9", a, old))
	}
	items = append(items, audienceComment("tt:comment:new", "tt:account:9", "tt:account:1", time.Now()))
	if _, err := s.Ingest(ctx, items, plan); err != nil {
		t.Fatal(err)
	}
	// With 30 days kept, the three of 40 days ago go, two a batch.
	moved, total := 0, 0
	for {
		n, err := s.RollupAudience(ctx, 30, 2)
		if err != nil {
			t.Fatal(err)
		}
		total += n
		moved++
		if n < 2 {
			break
		}
	}
	if total != 3 || moved != 2 {
		t.Fatalf("rolled %d rows in %d calls, want 3 in 2", total, moved)
	}
	month := old.In(s.Loc).Format("2006-01") + "-01"
	if n := count(t, s, `SELECT coalesce(sum(comments), 0) FROM analysis.audience_monthly m JOIN analysis.account_numbers a ON a.num = m.commenter
		WHERE a.account_id = 'tt:account:1' AND m.month = $1::date`, month); n != 2 {
		t.Fatalf("%d of account 1's comments in the monthly totals, want 2", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.audience_comments`); n != 1 {
		t.Fatalf("%d rows left, want today's", n)
	}
	// Read again, with 30 days kept: old.
	s.AudienceKeepDays = 30
	again := audienceComment("tt:comment:a", "tt:account:9", "tt:account:1", old)
	again.Version = 2
	if st, err := s.Ingest(ctx, []*core.Item{again}, plan); err != nil || st.Audience != (AudienceStats{Old: 1}) {
		t.Fatalf("read again after the roll-up: %+v %v", st.Audience, err)
	}
	if _, err := s.DB.Exec(ctx, `ANALYZE analysis.audience_comments, analysis.audience_monthly, analysis.account_numbers`); err != nil {
		t.Fatal(err)
	}
	z, err := s.AudienceSizes(ctx)
	if err != nil || z.CommentRows != 1 || z.MonthlyRows != 2 || z.Accounts != 3 || z.Bytes <= 0 {
		t.Fatalf("sizes %+v %v", z, err)
	}
}

// TestAudienceErasure: an erased account's rows go, as commenter and as
// the post's account, with its monthly totals and number; others stay.
func TestAudienceErasure(t *testing.T) {
	s := audienceStore(t)
	ctx := context.Background()
	at := time.Now().Add(-time.Hour)
	if _, err := s.Ingest(ctx, []*core.Item{
		audienceComment("tt:comment:1", "tt:account:9", "tt:account:1", at),
		audienceComment("tt:comment:2", "tt:account:9", "tt:account:2", at),
		audienceComment("tt:comment:3", "tt:account:1", "tt:account:2", at), // on account 1's post
	}, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.audience_monthly (owner, month, commenter, comments)
		SELECT o.num, '2026-01-01', a.num, 4 FROM analysis.account_numbers o, analysis.account_numbers a
		WHERE o.account_id = 'tt:account:9' AND a.account_id IN ('tt:account:1', 'tt:account:2')`); err != nil {
		t.Fatal(err)
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		n, err := eraseAudience(ctx, tx, "tt:account:1")
		if n != 3 {
			t.Errorf("deleted %d rows, want 3", n)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	got := audienceRows(t, s)
	for k := range got {
		if strings.Contains(k, "tt:account:1>") || strings.Contains(k, ">tt:account:1@") {
			t.Fatalf("an erased account's row left: %v", got)
		}
	}
	if len(got) != 1 {
		t.Fatalf("rows %v, want account 2's on 9", got)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.account_numbers WHERE account_id = 'tt:account:1'`); n != 0 {
		t.Fatal("the erased account's number is kept")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.audience_monthly`); n != 1 {
		t.Fatalf("%d monthly rows, want account 2's", n)
	}
	// Erasing an account with no rows changes nothing.
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		n, err := eraseAudience(ctx, tx, "tt:account:404")
		if n != 0 {
			t.Errorf("deleted %d for an account with none", n)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
