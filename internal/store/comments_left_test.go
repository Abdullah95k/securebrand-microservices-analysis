package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// readable are the comments that may be looked up, each by its ID.
func readable(t *testing.T, s *Store, before time.Time, counted bool) map[string]ReadComment {
	t.Helper()
	out := map[string]ReadComment{}
	for after := ""; ; {
		cs, last, err := s.ReadComments(context.Background(), after, 7, before, counted)
		if err != nil {
			t.Fatal(err)
		}
		if last == "" {
			return out
		}
		for _, c := range cs {
			out[c.ID] = c
		}
		after = last
	}
}

// leave has every comment leave that may.
func leave(t *testing.T, s *Store) int64 {
	t.Helper()
	var cs []ReadComment
	for _, c := range readable(t, s, time.Now().Add(time.Hour), false) {
		cs = append(cs, c)
	}
	n, err := s.LeaveComments(context.Background(), cs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// lines are a query's rows, as text.
func lines(t *testing.T, s *Store, q string, args ...any) []string {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (string, error) {
		vals, err := r.Values()
		return strings.TrimSpace(fmt.Sprintln(vals...)), err
	})
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

func same(t *testing.T, what string, got, want []string) {
	t.Helper()
	if slices.Equal(got, want) {
		return
	}
	t.Errorf("%s: %d rows, want %d", what, len(got), len(want))
	for _, l := range got {
		if !slices.Contains(want, l) {
			t.Logf("  more: %s", l)
		}
	}
	for _, l := range want {
		if !slices.Contains(got, l) {
			t.Logf("  gone: %s", l)
		}
	}
}

// TestLeavingChangesNoCount: the daily totals, the topics' and names' use, the
// bot scores and the commenters' languages are the same after the comments that
// were read have left, all at once or in two halves, and the post stays.
func TestLeavingChangesNoCount(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.AudienceEdges, s.AudienceKeepDays, s.CommentShare = true, 35, 1
	n := time.Now().In(s.Loc)
	base := time.Date(n.Year(), n.Month(), n.Day(), 9, 0, 0, 0, s.Loc).AddDate(0, 0, -4)
	const advert = "اربح جوال ايفون مجانا ادخل على الرابط الان وسجل رقمك"
	texts := []string{advert, "شبكة ضعيفة", "تم", "الخدمة ممتازة جدا اليوم والنت سريع ببغداد", "WOW   great", advert}
	results := []core.Result{
		{Lang: "ar", Dialect: "iraqi", Sentiment: "negative", Score: -0.5, Topics: []string{"services.internet", "@asiacell"}, Intent: "complaint", Urgent: true,
			Entities: []core.Entity{{ID: "asiacell", Name: "Asiacell", Type: "brand", Sentiment: "negative", Score: -0.5}, {Name: "شي", Type: "other", Sentiment: "neutral"}}},
		{Lang: "ar", Dialect: "gulf", Sentiment: "positive", Score: 0.75, Topics: []string{"services.internet"}, AdType: "paid", Legal: []string{"fraud_scam", "privacy"}},
		{Lang: "ar", Dialect: "other", Sentiment: "neutral", Intent: "giveaway_entry", Topics: []string{"new.topic"}},
		{Lang: "en", Sentiment: "mixed", Score: 0.25, Spam: true,
			Entities: []core.Entity{{ID: "asiacell", Name: "Asiacell", Type: "brand", Sentiment: "positive", Score: 1}, {ID: "zain", Name: "Zain", Type: "brand", Sentiment: "neutral"}}},
		{Lang: "tr", Sentiment: "neutral"},
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.topics (topic_id, name_en, status, source, ord) VALUES ('new.topic', 'New', 'candidate', 'llm', 9001)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.entities (entity_id, name, type) VALUES ('asiacell', 'Asiacell', 'brand'), ('zain', 'Zain', 'brand')
		ON CONFLICT (entity_id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	var items []*core.Item
	for day := range 3 {
		for p := range 3 {
			post := erItem(fmt.Sprintf("fb:post:%d-%d", day, p), core.KindPost, "fb:account:7", "fb:account:7", base.AddDate(0, 0, day).Add(time.Duration(p)*time.Hour))
			post.Platform = "facebook"
			items = append(items, post)
			for i := range 14 {
				// Two people known by their handle under many codes, one by a
				// number, one known by nothing, one with a single comment a day.
				code, handle := fmt.Sprintf("pfbid%d-%d-%d", day, p, i), []string{"win.one", "Win.Two", "", "", ""}[i%5]
				if i%5 == 3 {
					code = "4242"
				}
				if i == 4 {
					code = "55"
				}
				it := codeItem(fmt.Sprintf("%d-%d-%d", day, p, i), code, handle, texts[(i+p)%len(texts)], post.CreatedAt)
				it.ThreadID, it.ParentID = post.ContentID, post.ContentID
				if i%3 == 0 { // within a minute of the post
					it.CreatedAt = it.CreatedAt.Add(30 * time.Second)
				} else {
					it.CreatedAt = it.CreatedAt.Add(time.Duration(i) * time.Hour)
				}
				items = append(items, it)
			}
		}
	}
	// One without a writer, and one of the page itself.
	silent := codeItem("silent", "1", "", texts[1], base)
	silent.AuthorID, silent.AuthorKey, silent.Accounts = "", nil, nil
	own := codeItem("own", "7", "page", texts[3], base)
	own.AuthorIsSource = true
	items = append(items, silent, own)
	if _, err := s.Ingest(ctx, items, plan); err != nil {
		t.Fatal(err)
	}
	for i, it := range items {
		write(t, s, it, results[i%len(results)])
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.authors (platform, author_key, score, level, scored_at) VALUES ('facebook', 'fb:account:4242', 90, 'bot', now())`); err != nil {
		t.Fatal(err)
	}

	type view map[string][]string
	see := func() view {
		t.Helper()
		v := view{}
		for d := range 5 {
			if err := s.RecomputeDay(ctx, base.AddDate(0, 0, d)); err != nil {
				t.Fatal(err)
			}
		}
		for _, r := range rollups {
			v[r.table] = lines(t, s, `SELECT `+r.columns()+` FROM analysis.`+r.table+` ORDER BY `+strings.Join(r.keys, ", "))
			if len(v[r.table]) == 0 {
				t.Fatalf("%s is empty", r.table)
			}
		}
		sigs, err := s.AuthorSignals(ctx, base.AddDate(0, 0, -1), 3, 2)
		if err != nil || len(sigs) < 4 {
			t.Fatalf("%d writers scored (%v)", len(sigs), err)
		}
		for _, a := range sigs {
			// A comment that has left has its hour alone.
			a.FirstSeen, a.LastSeen = a.FirstSeen.UTC().Truncate(time.Hour), a.LastSeen.UTC().Truncate(time.Hour)
			key := string(a.AuthorKey)
			slices.SortFunc(a.Keys, func(x, y []byte) int { return strings.Compare(string(x), string(y)) })
			v["bots"] = append(v["bots"], fmt.Sprintf("%s keys %s: %+v", key, a.Keys, struct {
				core.AuthorSignals
				AuthorKey, Keys bool
			}{AuthorSignals: a}))
		}
		slices.Sort(v["bots"])
		if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			return audienceLanguages(ctx, tx, base.AddDate(0, 0, -1), base.AddDate(0, 0, 5))
		}); err != nil {
			t.Fatal(err)
		}
		v["languages"] = lines(t, s, `SELECT n.account_id, l.* FROM analysis.audience_languages l JOIN analysis.account_numbers n ON n.num = l.commenter
			WHERE n.account_id <> 'fb:account:7' ORDER BY 1`) // the page: nobody's commenter
		uses, err := s.TopicUses(ctx)
		if err != nil {
			t.Fatal(err)
		}
		v["topic uses"] = []string{fmt.Sprint(uses)}
		tops, err := s.Topics(ctx, "candidate", 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range tops {
			v["candidates"] = append(v["candidates"], fmt.Sprintf("%s %d", x.ID, x.Seen))
		}
		use, err := s.TopicsUse(ctx, base, 1)
		if err != nil {
			t.Fatal(err)
		}
		v["topics rest"] = []string{fmt.Sprintf("%+v", use)}
		n, err := s.TopicItems(ctx, []string{"new.topic", "services.internet"})
		if err != nil {
			t.Fatal(err)
		}
		v["topic items"] = []string{fmt.Sprint(n)}
		since, err := s.PastSince(ctx)
		if err != nil {
			t.Fatal(err)
		}
		v["names"] = []string{fmt.Sprintf("asiacell %d zain %d", since.Named("asiacell"), since.Named("zain"))}
		return v
	}
	before := see()
	comments := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE kind <> 'post'`)
	check := func(when string) {
		t.Helper()
		after := see()
		for k := range before {
			same(t, when+", "+k, after[k], before[k])
		}
	}
	var half []ReadComment
	all := readable(t, s, time.Now().Add(time.Hour), false)
	if len(all) != comments {
		t.Fatalf("%d of %d comments may be looked up", len(all), comments)
	}
	for _, it := range items {
		if c, ok := all[it.ContentID]; ok && len(half) < comments/2 {
			half = append(half, c)
		}
	}
	if n, err := s.LeaveComments(ctx, half, time.Now()); err != nil || n != int64(len(half)) {
		t.Fatalf("%d of %d left: %v", n, len(half), err)
	}
	check("half of them left")
	if n := leave(t, s); n != int64(comments-len(half)) {
		t.Fatalf("%d left, want %d", n, comments-len(half))
	}
	check("all of them left")
	for _, q := range []string{`content_items WHERE kind <> 'post'`, `analyses WHERE kind <> 'post'`, `content_index WHERE split_part(content_id, ':', 2) <> 'post'`,
		`entity_mentions WHERE split_part(content_id, ':', 2) <> 'post'`} {
		if n := count(t, s, `SELECT count(*) FROM analysis.`+q); n != 0 {
			t.Errorf("%d are still in %s", n, q)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items`); n != 9 {
		t.Errorf("%d posts, want 9", n)
	}
	// The one without a writer, the page's own: remembered for two weeks. The
	// others' memory is in the comment network.
	if n := count(t, s, `SELECT count(*) FROM analysis.comments_left`); n == 0 || n >= comments/2 {
		t.Errorf("%d in the short memory", n)
	}

	mentions := count(t, s, `SELECT sum(mentions) FROM analysis.rollup_entity_daily`)
	// An entity and a topic merged after they left take their totals along.
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.topics (topic_id, name_en, status, source, ord) VALUES ('old.topic', 'Old', 'approved', 'seed', 9002)`); err != nil {
		t.Fatal(err)
	}
	into := "old.topic"
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := mergeEntity(ctx, tx, "zain", "asiacell"); err != nil {
			return err
		}
		return s.repointTopic(ctx, tx, "new.topic", &into)
	}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.rollup_dirty`); n == 0 {
		t.Error("no day is to be rebuilt after the merges")
	}
	after := see()
	for _, k := range []string{"rollup_entity_daily", "rollup_entity_topic_daily", "rollup_topic_daily", "topic uses"} {
		if got := strings.Join(after[k], "\n"); strings.Contains(got, "zain") || strings.Contains(got, "new.topic") {
			t.Errorf("%s still has what was merged:\n%s", k, got)
		}
	}
	if got := count(t, s, `SELECT sum(mentions) FROM analysis.rollup_entity_daily`); got != mentions {
		t.Errorf("%d mentions after the merge, want %d", got, mentions)
	}
}

// TestWhichCommentsMayLeave: those every route is done with, of a day already
// counted; not a post, one that waits, failed or changed since it was looked
// up, nor one whose picture waits.
func TestWhichCommentsMayLeave(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare = 1
	at := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	items := map[string]*core.Item{}
	for _, k := range []string{"read", "waits", "failed", "picture", "seen", "edited", "again", "empty", "deleted"} {
		it := comment("fb:comment:"+k, "نص "+k, at, "u-"+k)
		it.Version = at.UnixMicro()
		items[k] = it
	}
	items["empty"].Text = ""
	items["post"] = &core.Item{ContentID: "fb:post:1", Platform: "facebook", Kind: core.KindPost, SourceID: "fb:page:1", CreatedAt: at, ObservedAt: at,
		Text: "منشور", Status: core.StatusVisible, Version: at.UnixMicro()}
	for k, it := range items {
		if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
			t.Fatal(err)
		}
		if k != "waits" && k != "failed" && k != "empty" {
			write(t, s, it, core.Result{})
		}
	}
	gone := *items["deleted"]
	gone.Status, gone.Version, gone.ObservedAt = core.StatusDeleted, gone.Version+1, at.Add(time.Minute)
	if _, err := s.Ingest(ctx, []*core.Item{&gone}, plan); err != nil {
		t.Fatal(err)
	}
	for k, state := range map[string]string{"picture": "pending", "seen": "done"} {
		if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{{MediaID: "m-" + k, OwnerContentID: "fb:comment:" + k, Platform: "facebook",
			SourceID: "fb:page:1", Kind: "photo", Role: "comment", Bucket: "b", Key: "k", AckFormat: "fb"}}, "analysis"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET state = $2 WHERE media_id = $1`, "m-"+k, state); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.Exec(ctx, `WITH q AS (DELETE FROM analysis.analysis_queue WHERE content_id = 'fb:comment:failed' RETURNING created_at, content_id)
		UPDATE analysis.content_index i SET state = 'failed' FROM q WHERE i.content_id = q.content_id`); err != nil {
		t.Fatal(err)
	}
	ids := func(m map[string]ReadComment) string {
		var out []string
		for id := range m {
			out = append(out, strings.TrimPrefix(id, "fb:comment:"))
		}
		slices.Sort(out)
		return fmt.Sprint(out)
	}
	if got := ids(readable(t, s, time.Now().Add(-time.Hour), false)); got != "[]" {
		t.Errorf("too soon: %s", got)
	}
	soon := time.Now().Add(time.Minute)
	if got := ids(readable(t, s, soon, true)); got != "[]" {
		t.Errorf("before their day was counted: %s", got)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.keyword_discovery_days (day, items, matched, groups, terms) VALUES ((now() AT TIME ZONE 'Asia/Baghdad')::date, 1, 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	cs := readable(t, s, soon, true)
	if got := ids(cs); got != "[again deleted edited empty read seen]" {
		t.Fatalf("may leave: %s", got)
	}
	if c := cs["fb:comment:empty"]; c.Read {
		t.Error("one without a text was read")
	}
	if c := cs["fb:comment:read"]; !c.Read || c.ReadingVersion == 0 || string(c.InputHash) != string(items["read"].InputHash()) || c.Text != items["read"].Text ||
		!c.Observed().Equal(at) || c.AnalyzedAt.Before(at) {
		t.Errorf("%+v", c)
	}

	// Since then one was edited, and one read again.
	edited := *items["edited"]
	edited.Text, edited.Version = "نص جديد", edited.Version+1
	if _, err := s.Ingest(ctx, []*core.Item{&edited}, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.content_index SET analysis_version = analysis_version + 1 WHERE content_id = 'fb:comment:again'`); err != nil {
		t.Fatal(err)
	}
	var all []ReadComment
	for _, c := range cs {
		all = append(all, c)
	}
	if n, err := s.LeaveComments(ctx, all, time.Now()); err != nil || n != 4 {
		t.Fatalf("%d left, want 4: %v", n, err)
	}
	if got := fmt.Sprint(lines(t, s, `SELECT content_id FROM analysis.content_index ORDER BY 1`)); got !=
		"[fb:comment:again fb:comment:edited fb:comment:failed fb:comment:picture fb:comment:waits fb:post:1]" {
		t.Errorf("still here: %s", got)
	}
	// Once more, with what was looked up before: nothing happens.
	if n, err := s.LeaveComments(ctx, all, time.Now()); err != nil || n != 0 {
		t.Fatalf("%d left again: %v", n, err)
	}
}

// TestReadOnceThoughItLeft: a comment that was read and has left isn't stored,
// held or queued again when it comes again with the same text, whether its
// memory is in the comment network or beside it; with another text it is, and
// is then like any other.
func TestReadOnceThoughItLeft(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.CommentTop, s.AudienceEdges, s.AudienceKeepDays, s.ReadGoes, s.HoldsGo = 1, 1, true, 35, true, true
	now := time.Now().UTC().Truncate(time.Second)
	at := now.Add(-2 * time.Hour)
	with := counted(comment("fb:comment:1", "Hello   شبكة ضعيفة", at, "fb:account:9"), 7)
	with.AuthorID = "fb:account:9"
	without := counted(comment("fb:comment:2", "بلا كاتب", at, ""), 3)
	without.AuthorKey = nil
	old := counted(comment("fb:comment:3", "قديم", now.AddDate(0, 0, -30), "fb:account:9"), 2)
	old.AuthorID = "fb:account:9"
	items := []*core.Item{with, without, old}
	for _, it := range items {
		it.Version = at.UnixMicro()
	}
	if _, err := s.Ingest(ctx, items, plan); err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		write(t, s, it, core.Result{})
	}
	if n := leave(t, s); n != 3 {
		t.Fatalf("%d left, want 3", n)
	}
	if got := fmt.Sprint(count(t, s, `SELECT count(*) FROM analysis.audience_comments WHERE read_text IS NOT NULL`),
		count(t, s, `SELECT count(*) FROM analysis.comments_left`)); got != "2 2" { // the old one in both
		t.Errorf("remembered: %s, want 2 2", got)
	}

	here := func() string {
		t.Helper()
		return fmt.Sprint(count(t, s, `SELECT count(*) FROM analysis.content_index`), count(t, s, `SELECT count(*) FROM analysis.comment_holds`),
			count(t, s, `SELECT count(*) FROM analysis.analysis_queue`))
	}
	send := func(it *core.Item, change func(*core.Item)) IngestStats {
		t.Helper()
		again := *it
		again.Version++
		again.ObservedAt = again.ObservedAt.Add(time.Minute)
		change(&again)
		st, err := s.Ingest(ctx, []*core.Item{&again}, plan)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	for _, it := range items {
		if st := send(it, func(it *core.Item) { it.Score = 90; it.Text = " " + strings.ToUpper(it.Text) + "\n" }); st.New != 0 || st.Unchanged != 1 {
			t.Errorf("%s came again: %+v", it.ContentID, st)
		}
	}
	if got := here(); got != "0 0 0" {
		t.Errorf("here, held, queued: %s", got)
	}
	// Its new likes count, but it isn't fetched to be read.
	if n := count(t, s, `SELECT score FROM analysis.comment_ranks WHERE content_id = 'fb:comment:1'`); n != 90 {
		t.Errorf("score %d, want 90", n)
	}
	if run, err := s.RankComments(ctx, 3, 1, 100, plan); err != nil || run.Fetch != 0 || run.Posts != 1 {
		t.Errorf("ranked: %+v, %v", run, err)
	}

	// Edited: read again, and its memory is as if it never left.
	for _, it := range items {
		if st := send(it, func(it *core.Item) { it.Text += " وبعد" }); st.New != 1 || st.Unchanged != 0 {
			t.Errorf("%s came with another text: %+v", it.ContentID, st)
		}
	}
	if got := here(); got != "3 0 3" {
		t.Errorf("here, held, queued: %s, want 3 0 3", got)
	}
	if got := fmt.Sprint(count(t, s, `SELECT count(*) FROM analysis.audience_comments WHERE read_text IS NOT NULL OR read_flags IS NOT NULL`),
		count(t, s, `SELECT count(*) FROM analysis.comments_left`), count(t, s, `SELECT count(*) FROM analysis.comment_ranks WHERE was_read`)); got != "0 0 0" {
		t.Errorf("still remembered as left: %s", got)
	}

	// Off, nobody asks: what had left is read again.
	for _, it := range items {
		it.Text += " وبعد"
		it.Version++
		write(t, s, it, core.Result{})
	}
	if n := leave(t, s); n != 3 {
		t.Fatalf("%d left, want 3", n)
	}
	s.ReadGoes = false
	if st := send(with, func(*core.Item) {}); st.New != 1 {
		t.Errorf("with the setting off: %+v", st)
	}

	// The short memory goes after two weeks.
	for days, want := range map[int]string{13: "0 2", 16: "2 0"} {
		n, err := s.ForgetLeft(ctx, time.Now().AddDate(0, 0, days), 10)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(n, " ", count(t, s, `SELECT count(*) FROM analysis.comments_left`)); days == 13 && got != want {
			t.Errorf("after %d days: %s, want %s", days, got, want)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comments_left`); n != 0 {
		t.Errorf("%d are still remembered after 16 days", n)
	}
}

// TestDeletedReadCommentLeaves: a deleted comment that was read stays known as
// deleted once it has left, so it takes no place among its post's top ones,
// before and after.
func TestDeletedReadCommentLeaves(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.CommentTop, s.HoldsGo, s.ReadGoes = 1, 1, true, true
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	a, b := counted(comment("fb:comment:1", "نص", at, "u1"), 9), counted(comment("fb:comment:2", "نص ثاني", at, "u2"), 8)
	for _, it := range []*core.Item{a, b} {
		it.Version = at.UnixMicro()
		if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
			t.Fatal(err)
		}
		write(t, s, it, core.Result{})
	}
	del := func(it *core.Item) {
		t.Helper()
		x := *it
		x.Status, x.Text, x.ObservedAt, x.Version = core.StatusDeleted, "", at.Add(time.Minute), x.Version+1
		if _, err := s.Ingest(ctx, []*core.Item{&x}, plan); err != nil {
			t.Fatal(err)
		}
	}
	del(a) // before it leaves
	if n := leave(t, s); n != 2 {
		t.Fatalf("%d left, want 2", n)
	}
	del(b) // after
	if got := fmt.Sprint(lines(t, s, `SELECT content_id, score, was_read FROM analysis.comment_ranks ORDER BY 1`)); got !=
		"[fb:comment:1 -1 true fb:comment:2 -1 true]" {
		t.Errorf("ranks: %s", got)
	}
}

// TestReadPasses: a pass goes on where it stopped, the next begins 12 hours
// after it or once another day was counted, and the last whole one says how
// much ClickHouse lacked.
func TestReadPasses(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Date(2027, 1, 9, 0, 0, 0, 0, time.UTC)
	open := func(now time.Time, counted bool) *ReadPass {
		t.Helper()
		p, err := s.OpenReadPass(ctx, now, counted)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	state := func() string {
		t.Helper()
		since, share, err := s.ReadPassState(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%s %.2f", since.UTC().Format("02 15:04"), share)
	}
	if got := state(); got != "01 00:00 0.00" {
		t.Errorf("before the first: %s", got)
	}
	p := open(at, true)
	p.After, p.Comments, p.There, p.Recent, p.RecentOpen, p.Gone = "x", 10, 8, 4, 1, 8
	if err := s.SaveReadPass(ctx, *p, nil); err != nil {
		t.Fatal(err)
	}
	if again := open(at.Add(20*time.Hour), true); *again != *p {
		if again.Started = again.Started.UTC(); *again != *p {
			t.Fatalf("it goes on as %+v, want %+v", again, p)
		}
	}
	if got := state(); got != "09 00:00 0.00" {
		t.Errorf("under way: %s", got)
	}
	end := at.Add(time.Hour)
	if err := s.SaveReadPass(ctx, *p, &end); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != "09 00:00 0.25" {
		t.Errorf("ended: %s", got)
	}
	if p := open(at.Add(3*time.Hour), true); p != nil {
		t.Fatalf("the next began at once: %+v", p)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.keyword_discovery_days (day, items, matched, groups, terms, counted_at) VALUES ('2027-01-08', 1, 1, 1, 1, $1)`,
		at.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if p := open(at.Add(3*time.Hour), false); p != nil {
		t.Fatalf("a counted day matters though none is waited for: %+v", p)
	}
	if p := open(at.Add(3*time.Hour), true); p == nil || p.After != "" || p.Comments != 0 {
		t.Fatalf("after a day was counted: %+v", p)
	} else if err := s.SaveReadPass(ctx, *p, &end); err != nil {
		t.Fatal(err)
	}
	if p := open(at.Add(14*time.Hour), true); p != nil {
		t.Fatalf("too soon: %+v", p)
	}
	if p := open(at.Add(15*time.Hour), true); p == nil {
		t.Fatal("none after 12 hours")
	}
}

// TestPlatformOf: an account's platform as SQL reads it from its ID is the one
// items carry.
func TestPlatformOf(t *testing.T) {
	s := testStore(t)
	for _, code := range []string{"fb", "ig", "tt", "yt", "xx"} {
		var got string
		if err := s.DB.QueryRow(context.Background(), `SELECT `+platformOf("$1::text"), code+":account:1").Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := adapter.PlatformName(code); got != want {
			t.Errorf("%s: %q, want %q", code, got, want)
		}
	}
}

// TestEraseAfterTheyLeft: a page's erasure reaches the totals its comments left
// behind, and a commenter's takes what is remembered of theirs.
func TestEraseAfterTheyLeft(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.AudienceEdges, s.AudienceKeepDays, s.ErasureKey = 1, true, 35, []byte(strings.Repeat("k", 32))
	at := time.Now().UTC().Add(-2 * time.Hour)
	const page, writer = "tt:account:9", "tt:account:5"
	for i := range 3 {
		it := erItem(fmt.Sprintf("tt:comment:%d", i), core.KindComment, page, writer, at)
		if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
			t.Fatal(err)
		}
		write(t, s, it, core.Result{Topics: []string{"services.internet"}, Legal: []string{"privacy"},
			Entities: []core.Entity{{ID: "asiacell", Name: "Asiacell", Type: "brand", Sentiment: "neutral"}}})
	}
	if n := leave(t, s); n != 3 {
		t.Fatalf("%d left, want 3", n)
	}
	erase := func(id string) {
		t.Helper()
		if _, err := s.ErasePersonal(ctx, core.PersonalErasure{RequestID: "r-" + id, Subject: core.ErasureAccount, Platform: "tt", SubjectID: id, ReplacementID: "tt:account:erased:r" + id[len("tt:account:"):], RequestedAt: time.Now()}, ContractConsumer); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.audience_comments WHERE read_text IS NOT NULL`); n != 3 {
		t.Fatalf("%d remembered, want 3", n)
	}
	erase(writer)
	if n := count(t, s, `SELECT count(*) FROM analysis.audience_comments`); n != 0 {
		t.Errorf("%d rows of an erased commenter", n)
	}
	erase(page)
	if err := s.RecomputeDay(ctx, at); err != nil {
		t.Fatal(err)
	}
	for _, tb := range []string{"rollup_source_daily", "rollup_topic_daily", "rollup_entity_daily", "rollup_flag_daily"} {
		for _, tb := range []string{tb, tb + "_left"} {
			if got := lines(t, s, `SELECT source_id = '`+page+`', count(*) FROM analysis.`+tb+` GROUP BY 1`); len(got) != 1 || strings.HasPrefix(got[0], "true") {
				t.Errorf("%s after the page's erasure: %v", tb, got)
			}
		}
	}
	if got := fmt.Sprint(lines(t, s, `SELECT items FROM analysis.rollup_source_daily`)); got != "[3]" {
		t.Errorf("comments counted: %s, want [3]", got)
	}
}
