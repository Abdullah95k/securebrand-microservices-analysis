package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

func nameSet(event string, at time.Time, names ...string) NameSet {
	return NameSet{EventID: event, SentAt: at, Names: names}
}

// TestStoreNameSet (D-112): a newer record replaces the set; the same one
// again, or an older one, is passed over; a name that leaves loses its text
// and keeps its row, and is a new row when listed again; an empty list is a
// set too.
func TestStoreNameSet(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if st, err := s.NameSetState(ctx); err != nil || st.EventID != "" || st.Halved() {
		t.Fatalf("no set yet: %+v %v", st, err)
	}
	if f, err := s.LoadNames(ctx); err != nil || f.Len() != 0 || f.Find("زين") != nil {
		t.Fatalf("no set yet: %+v %v", f, err)
	}
	at := time.Unix(1_800_000_000, 0).UTC()
	put := func(set NameSet, want NameSetResult) {
		t.Helper()
		got, err := s.StoreNameSet(ctx, set)
		if err != nil || got != want {
			t.Fatalf("%s: %+v %v, want %+v", set.EventID, got, err, want)
		}
	}
	put(nameSet("e1", at, "asiacell", "korek", "zain", "زين"), NameSetResult{Outcome: NameSetStored, Names: 4, Added: 4})
	put(nameSet("e1", at, "asiacell", "korek", "zain", "زين"), NameSetResult{Outcome: NameSetRepeated, Names: 4, Before: 4})
	put(nameSet("e0", at.Add(-time.Second), "zain"), NameSetResult{Outcome: NameSetOlder, Names: 4, Before: 4})
	first, err := s.LoadNames(ctx)
	if err != nil || first.Len() != 4 || first.EventID != "e1" {
		t.Fatalf("%+v %v", first, err)
	}
	zain := first.Find("شبكة زين")
	if len(zain) != 1 || len(first.Find("Zain or Korek?")) != 2 {
		t.Fatalf("found %v", zain)
	}

	// A name that is one of the set's as a whole, not one that only holds one.
	for name, want := range map[string]bool{"Zain": true, "زين": true, "ZAIN": true, "Zain Cash": false, "شبكة زين": false, "": false, "ooredoo": false} {
		if first.Is(name) != want {
			t.Errorf("Is(%q) = %v", name, !want)
		}
	}
	if (*NameFinder)(nil).Is("zain") {
		t.Error("no set: nothing is in it")
	}

	// Two go, one comes: زين moves from place 3 to 2 and stays the same row.
	put(nameSet("e2", at.Add(time.Hour), "asiacell", "ooredoo", "زين"), NameSetResult{Outcome: NameSetStored, Names: 3, Before: 4, Added: 1, Lost: 2})
	f, err := s.LoadNames(ctx)
	if err != nil || !slices.Equal(f.Find("شبكة زين"), zain) || f.Find("korek") != nil || f.ids[2] != zain[0] {
		t.Fatalf("after e2: %+v %v", f, err)
	}
	var gone, texts int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE removed_at IS NOT NULL AND text IS NULL AND place IS NULL),
		count(text) FROM analysis.tracked_names`).Scan(&gone, &texts); err != nil || gone != 2 || texts != 3 {
		t.Fatalf("%d gone, %d texts, %v", gone, texts, err)
	}
	st, err := s.NameSetState(ctx)
	if err != nil || st.EventID != "e2" || st.Names != 3 || st.Before != 4 || st.Lost != 2 || !st.SentAt.Equal(at.Add(time.Hour)) || st.Halved() {
		t.Fatalf("%+v %v", st, err)
	}
	// korek comes back as a new row; two of three go: more than half.
	put(nameSet("e3", at.Add(2*time.Hour), "korek", "زين"), NameSetResult{Outcome: NameSetStored, Names: 2, Before: 3, Added: 1, Lost: 2})
	if st, err = s.NameSetState(ctx); err != nil || !st.Halved() {
		t.Fatalf("%+v %v", st, err)
	}
	put(nameSet("e4", at.Add(3*time.Hour)), NameSetResult{Outcome: NameSetStored, Before: 2, Lost: 2})
	if f, err = s.LoadNames(ctx); err != nil || f.Len() != 0 || f.EventID != "e4" || f.Find("korek") != nil {
		t.Fatalf("empty: %+v %v", f, err)
	}
	if err := s.DB.QueryRow(ctx, `SELECT count(text) FROM analysis.tracked_names`).Scan(&texts); err != nil || texts != 0 {
		t.Fatalf("%d texts kept of an empty set, %v", texts, err)
	}
}

// TestTrackedNamesCounting (D-112): a comment holding a name is counted
// once, the first time it comes, as extra when nothing else has it read;
// nothing is read by it. A comment sent again, an edit, a post and a comment
// read later as top aren't counted. A set's count over the stored comments
// and the report give the same figures by place, with the cost.
func TestTrackedNamesCounting(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.CommentTop = 0.10, 3
	now := time.Now().UTC()
	at := now.Add(-time.Hour).Truncate(time.Second)
	if _, err := s.StoreNameSet(ctx, nameSet("e1", at, "كورك", "نجمة", "زين")); err != nil {
		t.Fatal(err)
	}
	f, err := s.LoadNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	look := func(it *core.Item) Plan {
		p := plan(it)
		if it.Kind != core.KindPost {
			p.Looked, p.Names = true, f.Find(it.Text)
		}
		if strings.Contains(it.Text, "مشهور") {
			p.Read = core.ReadBrand
		}
		return p
	}
	ids, in := outOfSample("fb:comment:n", 0.10, 5)
	items := func() []*core.Item {
		return []*core.Item{
			counted(comment(ids[0], "شبكة زين تعبانة", at, "u0"), 0), // extra
			counted(comment(ids[1], "زين لو كورك؟", at, "u1"), 0),    // extra, two names
			counted(comment(ids[2], "مشهور وعنده زين", at, "u2"), 0), // read already
			counted(comment(ids[3], "صباح الخير", at, "u3"), 0),      // none
			counted(comment(in, "كورك أحسن", at, "u4"), 0),           // in the sample
		}
	}
	st, err := s.Ingest(ctx, items(), look)
	if err != nil {
		t.Fatal(err)
	}
	if st.Names != (NameTotals{Comments: 5, Named: 4, Extra: 2}) || st.New != 2 || st.NotSampled != 3 {
		t.Fatalf("%+v: want 5 looked through, 4 with a name, 2 extra; read as before", st)
	}
	// The same ones again, and a held one that climbs into the top.
	again := items()
	again[0].Score, again[0].ObservedAt = 9, now
	if st, err = s.Ingest(ctx, again, look); err != nil || st.Names != (NameTotals{}) {
		t.Fatalf("again: %+v %v", st.Names, err)
	}
	run, err := s.RankComments(ctx, 3, 1, 10, look)
	if err != nil || run.Read["facebook"][core.ReadTop] != 1 {
		t.Fatalf("%+v %v", run, err)
	}
	day := now.In(s.Loc).Format(time.DateOnly)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(q string, args ...any) (n NameTotals) {
		t.Helper()
		if err := s.DB.QueryRow(ctx, q, args...).Scan(&n.Comments, &n.Named, &n.Extra); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT comments, named, extra FROM analysis.tracked_name_totals WHERE day = $1::date`, day); n != (NameTotals{5, 4, 2}) {
		t.Fatalf("the day's totals %+v", n)
	}
	for place, want := range map[int]NameTotals{0: {0, 2, 1}, 2: {0, 3, 2}} {
		if n := count(`SELECT 0, named, extra FROM analysis.tracked_name_daily WHERE day = $1::date AND name_id = $2`, day, f.ids[place]); n != want {
			t.Errorf("place %d: %+v, want %+v", place, n, want)
		}
	}

	// Over the stored comments: the one read as top isn't extra any more.
	n, done, err := s.CountStoredNames(ctx, f, 100)
	if err != nil || !done || n != (NameTotals{5, 4, 1}) {
		t.Fatalf("stored: %+v %v %v", n, done, err)
	}
	if _, done, err = s.CountStoredNames(ctx, f, 100); err != nil || done {
		t.Fatalf("counted twice: %v %v", done, err)
	}

	// The report: the first day counted isn't whole, so it is left out.
	exec(`UPDATE analysis.tracked_name_totals SET day = day - 1`)
	exec(`UPDATE analysis.tracked_name_daily SET day = day - 1`)
	r, err := s.NamesReport(ctx, now, 7, 7)
	if err != nil || r.Days != 0 || r.Total != (NameTotals{}) || r.PerComment != 0 || len(r.Lines) != 3 {
		t.Fatalf("%+v %v", r, err)
	}
	if l := r.Lines[2]; l.Place != 2 || l.Daily != (NameTotals{}) || l.Counted() != (NameTotals{5, 3, 1}) {
		t.Fatalf("%+v", l)
	}
	exec(`INSERT INTO analysis.tracked_name_totals (day, comments) VALUES ($1::date - 3, 7)`, day)
	exec(`UPDATE analysis.tracked_names SET added_at = added_at - interval '2 days'`)
	exec(`INSERT INTO analysis.provider_requests (request_id, lane, route, provider, model, status, items, cost_usd, created_at)
		SELECT gen_random_uuid(), 'batch', x.route, 'anthropic', 'm', 'done', x.items, x.usd, $1::timestamptz - interval '1 hour'
		FROM (VALUES ('comment', 80, 0.008), ('post', 20, 0.01), ('escalation', 10, 0.02)) AS x(route, items, usd)`, now)
	if r, err = s.NamesReport(ctx, now, 7, 7); err != nil || r.Days != 1 || r.Total != (NameTotals{5, 4, 2}) {
		t.Fatalf("%+v %v", r, err)
	}
	if l := r.Lines[0]; l.Daily != (NameTotals{5, 2, 1}) || l.Checked != (NameTotals{5, 2, 1}) || l.Common() {
		t.Errorf("%+v", l)
	}
	if want := 0.0001 + 0.02/100; r.PerComment < want-1e-9 || r.PerComment > want+1e-9 {
		t.Errorf("a comment costs %v, want %v", r.PerComment, want)
	}
	// A new set isn't counted over the stored comments yet.
	if _, err := s.StoreNameSet(ctx, nameSet("e2", now, "كورك")); err != nil {
		t.Fatal(err)
	}
	if set, err := s.NameSetState(ctx); err != nil || set.Checked != (NameTotals{}) || !set.CheckedAt.IsZero() {
		t.Fatalf("%+v %v", set, err)
	}
	if _, done, err = s.CountStoredNames(ctx, f, 100); err != nil || done {
		t.Fatalf("an older set counted: %v %v", done, err)
	}
}

// TestNameTexts: counts over texts given, one a line, take the place of the
// stored comments' in the report.
func TestNameTexts(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if _, err := s.StoreNameSet(ctx, nameSet("e1", time.Unix(1, 0), "korek", "zain")); err != nil {
		t.Fatal(err)
	}
	f, err := s.LoadNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n, err := f.CountTexts(strings.NewReader("zain is down\n\n  \nhello\r\nZain and Korek " + strings.Repeat("x", 100_000)))
	if err != nil || n.NameTotals != (NameTotals{Comments: 3, Named: 2}) {
		t.Fatalf("%+v %v", n, err)
	}
	r, err := s.NamesReport(ctx, time.Now(), 7, 7)
	if err != nil {
		t.Fatal(err)
	}
	r = r.WithTexts(n)
	if r.Set.Checked != n.NameTotals || r.Lines[0].Counted() != (NameTotals{3, 1, 0}) || r.Lines[1].Counted() != (NameTotals{3, 2, 0}) {
		t.Fatalf("%+v", r)
	}
}

// TestNameLineCommon: a name is too common above 1% of at least 10,000
// comments, by the days counted once they have that many.
func TestNameLineCommon(t *testing.T) {
	for i, c := range []struct {
		daily, checked NameTotals
		common         bool
	}{
		{NameTotals{}, NameTotals{}, false},
		{NameTotals{}, NameTotals{9_999, 5_000, 0}, false},
		{NameTotals{}, NameTotals{10_000, 100, 0}, false},
		{NameTotals{}, NameTotals{10_000, 101, 0}, true},
		{NameTotals{500, 100, 0}, NameTotals{100_000, 10, 0}, false},
		{NameTotals{20_000, 10, 0}, NameTotals{100_000, 5_000, 0}, false},
		{NameTotals{20_000, 1_000, 0}, NameTotals{100_000, 10, 0}, true},
	} {
		if got := (NameLine{Daily: c.daily, Checked: c.checked}).Common(); got != c.common {
			t.Errorf("%d: %v, want %v (%s)", i, got, c.common, fmt.Sprint(c))
		}
	}
}
