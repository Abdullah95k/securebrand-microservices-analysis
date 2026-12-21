package store

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/dialect"
)

// prefixLabel labels a text by its prefix ("iraqi:", "en:", ...), as the
// local detector would; a text without one has no words (0).
func prefixLabel(text string) int16 {
	v, _, ok := strings.Cut(text, ":")
	if !ok {
		return 0
	}
	return dialect.Code(v)
}

func labelledComment(id, owner, author, text string, at time.Time) *core.Item {
	it := audienceComment(id, owner, author, at)
	it.Text = text
	return it
}

// labels reads each comment row's label by comment key, -1 when none.
func labels(t *testing.T, s *Store) map[int64]int16 {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `SELECT comment_key, coalesce(lang, -1) FROM analysis.audience_comments`)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64]int16{}
	var k int64
	var l int16
	if _, err := pgx.ForEachRow(rows, []any{&k, &l}, func() error { out[k] = l; return nil }); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestLanguageValues: the migration's numbers are the detector's.
func TestLanguageValues(t *testing.T) {
	s := testStore(t)
	rows, err := s.DB.Query(context.Background(), `SELECT value FROM analysis.language_values ORDER BY code`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, dialect.Values()) {
		t.Fatalf("language_values %q, the detector's %q", got, dialect.Values())
	}
}

// TestAudienceLabels (D-101 L2b): with the detector on, each comment row
// gets its text's label; a row counted before without one gets it when the
// comment is read again, and keeps the first one it got; a comment twice
// in a batch counts once. Rolled up, the labels go into monthly counts per
// commenter.
func TestAudienceLabels(t *testing.T) {
	s := audienceStore(t)
	ctx := context.Background()
	const page = "tt:account:9"
	at := time.Now().AddDate(0, 0, -1)
	// Off: no label.
	if _, err := s.Ingest(ctx, []*core.Item{labelledComment("tt:comment:1", page, "tt:account:1", "iraqi: شلونك", at)}, plan); err != nil {
		t.Fatal(err)
	}
	if l := labels(t, s); l[commentKey("tt:comment:1")] != -1 {
		t.Fatalf("labels with the detector off %v", l)
	}
	s.DialectLabel = prefixLabel
	again := labelledComment("tt:comment:1", page, "tt:account:1", "iraqi: شلونك", at)
	again.Version = 2
	twice := labelledComment("tt:comment:2", page, "tt:account:2", "en: hello", at)
	st, err := s.Ingest(ctx, []*core.Item{again, twice, twice, labelledComment("tt:comment:3", page, "tt:account:2", "😀", at)}, plan)
	if err != nil {
		t.Fatal(err)
	}
	// The batch's second copy is dropped before the network.
	if st.Audience != (AudienceStats{Counted: 2, Repeated: 1, Filled: 1}) {
		t.Fatalf("stats %+v", st.Audience)
	}
	iraqi, en := dialect.Code(dialect.Iraqi), dialect.Code(dialect.English)
	if len(st.Labels) != 3 || st.Labels[iraqi] != 1 || st.Labels[en] != 1 || st.Labels[0] != 1 {
		t.Fatalf("labels counted %v", st.Labels)
	}
	want := map[int64]int16{commentKey("tt:comment:1"): iraqi, commentKey("tt:comment:2"): en, commentKey("tt:comment:3"): 0}
	if l := labels(t, s); len(l) != 3 || l[commentKey("tt:comment:1")] != iraqi || l[commentKey("tt:comment:2")] != en ||
		l[commentKey("tt:comment:3")] != 0 {
		t.Fatalf("labels %v, want %v", l, want)
	}
	// A comment twice in one insert counts once, its labelled reading
	// kept, in either order.
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		added, filled, err := insertAudienceEdges(ctx, tx, []audienceEdge{
			{key: 100, day: "2026-12-20", owner: page, commenter: "tt:account:3", lang: -1},
			{key: 100, day: "2026-12-20", owner: page, commenter: "tt:account:3", lang: en},
			{key: 101, day: "2026-12-20", owner: page, commenter: "tt:account:3", lang: iraqi},
			{key: 101, day: "2026-12-20", owner: page, commenter: "tt:account:3", lang: -1}})
		if err == nil && (added != 2 || filled != 0) {
			t.Errorf("added %d, filled %d; want 2 and 0", added, filled)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if l := labels(t, s); l[100] != en || l[101] != iraqi {
		t.Fatalf("labels of a comment twice %v", l)
	}
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.audience_comments WHERE comment_key IN (100, 101)`); err != nil {
		t.Fatal(err)
	}
	// Read again with another label: the first stays.
	third := labelledComment("tt:comment:1", page, "tt:account:1", "gulf: شلونك", at)
	third.Version = 3
	if st, err := s.Ingest(ctx, []*core.Item{third}, plan); err != nil || st.Audience != (AudienceStats{Repeated: 1}) {
		t.Fatalf("read again: %+v %v", st.Audience, err)
	}
	if l := labels(t, s); l[commentKey("tt:comment:1")] != iraqi {
		t.Fatalf("label after another reading %v", l)
	}

	// Rolled up: rows of 40 days ago, two labelled iraqi, one en, one
	// without a label.
	old := time.Now().AddDate(0, 0, -40)
	month := old.In(s.Loc).Format("2006-01") + "-01"
	items := []*core.Item{
		labelledComment("tt:comment:o1", page, "tt:account:1", "iraqi: هلو", old),
		labelledComment("tt:comment:o2", page, "tt:account:1", "iraqi: شكو", old),
		labelledComment("tt:comment:o3", page, "tt:account:1", "en: hi", old),
	}
	if _, err := s.Ingest(ctx, items, plan); err != nil {
		t.Fatal(err)
	}
	s.DialectLabel = nil
	if _, err := s.Ingest(ctx, []*core.Item{labelledComment("tt:comment:o4", page, "tt:account:1", "iraqi: ماكو", old)}, plan); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RollupAudience(ctx, 30, 100); err != nil || n != 4 {
		t.Fatalf("rolled %d %v, want 4", n, err)
	}
	rows, err := s.DB.Query(ctx, `SELECT v.value || '=' || m.comments FROM analysis.audience_languages_monthly m
		JOIN analysis.account_numbers n ON n.num = m.commenter JOIN analysis.language_values v ON v.code = m.lang
		WHERE n.account_id = 'tt:account:1' AND m.month = $1::date ORDER BY v.value`, month)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"en=1", "iraqi=2"}) {
		t.Fatalf("monthly labels %v", got)
	}
	if n := count(t, s, `SELECT comments FROM analysis.audience_monthly m JOIN analysis.account_numbers n ON n.num = m.commenter
		WHERE n.account_id = 'tt:account:1' AND m.month = $1::date`, month); n != 4 {
		t.Fatalf("monthly total %d, want 4 (labelled or not)", n)
	}
}

// TestAudienceLanguagesDetected (D-101 L2b): a commenter's main language
// is the detector's most common label in the window, on any page (a tie
// goes to a dialect); the AI's dialect wins over a plain "ar"; the AI's
// value alone counts for a commenter without labels; texts without words
// and rows before the window don't count.
func TestAudienceLanguagesDetected(t *testing.T) {
	s := audienceStore(t)
	s.CommentShare = 1 // all stored, so the AI's readings can be written
	ctx := context.Background()
	now := time.Now()
	end, _, _ := AudienceWindow(now, s.Loc, 30)
	at := end.Add(-12 * time.Hour) // yesterday, in the window
	const page, other = "tt:account:9", "tt:account:8"
	s.DialectLabel = prefixLabel
	byID := map[string]*core.Item{}
	var items []*core.Item
	add := func(id, owner, author, text string, when time.Time) {
		it := labelledComment(id, owner, author, text, when)
		items = append(items, it)
		byID[id] = it
	}
	add("tt:comment:1a", page, "tt:account:1", "iraqi: شلونك", at)
	add("tt:comment:1b", other, "tt:account:1", "iraqi: شكو ماكو", at) // another page counts too
	add("tt:comment:1c", page, "tt:account:1", "ar: السلام", at)
	add("tt:comment:2a", page, "tt:account:2", "ar: مرحبا", at)
	add("tt:comment:2b", page, "tt:account:2", "ar: اهلا", at)
	add("tt:comment:3a", page, "tt:account:3", "ar: مرحبا", at)
	add("tt:comment:5a", page, "tt:account:5", "en: nice", at)
	add("tt:comment:5b", page, "tt:account:5", "😀", at)
	add("tt:comment:5c", page, "tt:account:5", "👍", at)
	add("tt:comment:6a", page, "tt:account:6", "iraqi: هلو", end.AddDate(0, 0, -35)) // before the window
	add("tt:comment:7a", page, "tt:account:7", "ar: مرحبا", at)
	add("tt:comment:7b", page, "tt:account:7", "levantine: كيفك", at)
	if _, err := s.Ingest(ctx, items, plan); err != nil {
		t.Fatal(err)
	}
	// Account 4's rows came before the detector.
	s.DialectLabel = nil
	add("tt:comment:4a", page, "tt:account:4", "مرحبا", at)
	if _, err := s.Ingest(ctx, items[len(items)-1:], plan); err != nil {
		t.Fatal(err)
	}
	for id, r := range map[string]core.Result{
		"tt:comment:2a": {Lang: "ar", Dialect: "gulf"},     // wins over the detector's "ar"
		"tt:comment:3a": {Lang: "en", Dialect: "none"},     // a language doesn't
		"tt:comment:4a": {Lang: "ar", Dialect: "egyptian"}, // the AI's alone
		"tt:comment:1a": {Lang: "ar", Dialect: "gulf"},     // the detector's dialect stays
	} {
		write(t, s, byID[id], r)
	}
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		return audienceLanguages(ctx, tx, end.AddDate(0, 0, -30), end)
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB.Query(ctx, `SELECT n.account_id || '=' || g.value FROM analysis.audience_languages g
		JOIN analysis.account_numbers n ON n.num = g.commenter ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tt:account:1=iraqi", "tt:account:2=gulf", "tt:account:3=ar", "tt:account:4=egyptian", "tt:account:5=en",
		"tt:account:7=levantine"}
	if !slices.Equal(got, want) {
		t.Fatalf("languages %v, want %v", got, want)
	}
}
