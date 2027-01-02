package store

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestNameJudge: a new name waits for 10,000 comments, is held back over
// 1% and passes after 7 whole days at or under it; one that passed is never
// held back by its counts; a person's choice stands before all of it.
func TestNameJudge(t *testing.T) {
	c := func(comments, named int64) NameTotals { return NameTotals{Comments: comments, Named: named} }
	for name, x := range map[string]struct {
		n      nameJudged
		choice string
		want   string
	}{
		"nothing counted":             {nameJudged{}, "", NameNew},
		"too few stored":              {nameJudged{checked: c(9_999, 9_000)}, "", NameNew},
		"too few, in 8 days":          {nameJudged{since: c(9_999, 0), days: 7}, "", NameNew},
		"1% of the stored":            {nameJudged{checked: c(10_000, 100)}, "", NameTrial},
		"over 1% of the stored":       {nameJudged{checked: c(10_000, 101)}, "", NameOver},
		"over 1% on its first days":   {nameJudged{checked: c(100_000, 0), since: c(20_000, 300), days: 1}, "", NameOver},
		"was over, isn't by its days": {nameJudged{state: NameOver, checked: c(100_000, 5_000), since: c(20_000, 100), days: 1}, "", NameTrial},
		"6 whole days":                {nameJudged{since: c(70_000, 70), days: 6}, "", NameTrial},
		"7 whole days":                {nameJudged{since: c(70_000, 700), days: 7}, "", NamePassed},
		"7 whole days, over":          {nameJudged{since: c(70_000, 701), days: 7}, "", NameOver},
		"7 days, only stored enough":  {nameJudged{checked: c(100_000, 0), since: c(500, 0), days: 7}, "", NameTrial},
		"a crisis after it passed":    {nameJudged{passed: true, since: c(700_000, 35_000), days: 7}, "", NamePassed},
		"released":                    {nameJudged{checked: c(100_000, 90_000)}, NameReleased, NameReleased},
		"held back by a person":       {nameJudged{passed: true}, NameHeld, NameHeld},
	} {
		if got := x.n.judge(x.choice); got != x.want {
			t.Errorf("%s: %s, want %s", name, got, x.want)
		}
	}
}

// namesTest is a store with a set of names, and helpers to fill its days.
type namesTest struct {
	*testing.T
	s   *Store
	ctx context.Context
	now time.Time
	f   *NameFinder
}

func newNames(t *testing.T, names ...string) *namesTest {
	t.Helper()
	x := &namesTest{T: t, s: testStore(t), ctx: context.Background()}
	x.s.CommentShare, x.s.CommentTop, x.s.NamesLimit, x.s.NamesHeldDays, x.s.ShortHolds = 0.10, 3, 20_000, 30, true
	// Noon, so an hour before and after are the same day.
	x.now = x.s.DayStart(time.Now()).Add(12 * time.Hour)
	x.set("e1", names...)
	return x
}

func (x *namesTest) set(event string, names ...string) {
	x.Helper()
	var n int64
	if err := x.s.DB.QueryRow(x.ctx, `SELECT count(*) FROM analysis.tracked_name_lists`).Scan(&n); err != nil {
		x.Fatal(err)
	}
	if _, err := x.s.StoreNameSet(x.ctx, nameSet(event, time.Unix(1_800_000_000+n, 0), names...)); err != nil {
		x.Fatal(err)
	}
	x.load()
}

func (x *namesTest) load() {
	x.Helper()
	var err error
	if x.f, err = x.s.LoadNames(x.ctx); err != nil {
		x.Fatal(err)
	}
}

func (x *namesTest) exec(q string, args ...any) {
	x.Helper()
	if _, err := x.s.DB.Exec(x.ctx, q, args...); err != nil {
		x.Fatal(err)
	}
}

func (x *namesTest) count(q string, args ...any) (n int64) {
	x.Helper()
	if err := x.s.DB.QueryRow(x.ctx, q, args...).Scan(&n); err != nil {
		x.Fatal(err)
	}
	return n
}

// day sets a day's counts, ago days before today: by place, named.
func (x *namesTest) day(ago int, comments int64, named map[int]int64) {
	x.Helper()
	day := x.s.DayStart(x.now).AddDate(0, 0, -ago).Format(time.DateOnly)
	x.exec(`INSERT INTO analysis.tracked_name_totals (day, comments) VALUES ($1::date, $2)
		ON CONFLICT (day) DO UPDATE SET comments = EXCLUDED.comments`, day, comments)
	for place, n := range named {
		x.exec(`INSERT INTO analysis.tracked_name_daily (day, name_id, named, extra) VALUES ($1::date, $2, $3, $3)
			ON CONFLICT (day, name_id) DO UPDATE SET named = EXCLUDED.named, extra = EXCLUDED.extra`, day, x.f.ids[place], n)
	}
}

func (x *namesTest) judge(release, hold []NameChoice) NameJudging {
	x.Helper()
	j, err := x.s.JudgeNames(x.ctx, x.now, release, hold)
	if err != nil || j.EventID == "" {
		x.Fatalf("%+v %v", j, err)
	}
	x.load()
	return j
}

func (x *namesTest) states(want map[string]int, j NameJudging) {
	x.Helper()
	if !maps.Equal(j.States, want) {
		x.Fatalf("states %v, want %v", j.States, want)
	}
}

// plan looks an arriving comment through, as the pipeline does.
func (x *namesTest) plan(it *core.Item) Plan {
	p := plan(it)
	if it.Kind != core.KindPost {
		p.Looked, p.Names = true, x.f.Find(it.Text)
		p.ReadNames = x.f.Readable(p.Names)
	}
	return p
}

func (x *namesTest) ingest(items ...*core.Item) IngestStats {
	x.Helper()
	st, err := x.s.Ingest(x.ctx, items, x.plan)
	if err != nil {
		x.Fatal(err)
	}
	return st
}

// unsampled gives n comments outside the sample.
func unsampled(prefix string, n int, text string, at time.Time) []*core.Item {
	ids, _ := outOfSample(prefix, 0.10, n)
	var items []*core.Item
	for i, id := range ids[:n] {
		items = append(items, counted(comment(id, text, at.Add(time.Duration(i)*time.Second), "u"), 0))
	}
	return items
}

func (x *namesTest) read(id string) string {
	x.Helper()
	var reason string
	if err := x.s.DB.QueryRow(x.ctx, `SELECT coalesce((SELECT read_reason || '/' || q.priority FROM analysis.content_items c
		LEFT JOIN analysis.analysis_queue q ON q.content_id = c.content_id WHERE c.content_id = $1), 'held')`, id).Scan(&reason); err != nil {
		x.Fatal(err)
	}
	return reason
}

// TestJudgeNames (owner D-112; the master, 22 Dec): an accepted name that
// jumps from 0.1% to 5% stays read, and the warning comes, with its place;
// a new name over 1% is held back until a person releases it, by event_id
// and place, also once a newer list has moved it.
func TestJudgeNames(t *testing.T) {
	x := newNames(t, "korek", "good", "zain")
	x.exec(`UPDATE analysis.tracked_names SET added_at = added_at - interval '20 days'`)
	x.day(9, 1, nil) // counting began: not a whole day
	for ago := 7; ago >= 1; ago-- {
		x.day(ago, 100_000, map[int]int64{0: 100, 1: 30_000})
	}
	j := x.judge(nil, nil)
	x.states(map[string]int{NamePassed: 2, NameOver: 1}, j)
	if j.Changed != 3 || len(j.HeldBack) != 1 || j.HeldBack[0] != (NamePlace{1, 0.3}) || j.Loud != 0 {
		t.Fatalf("%+v", j)
	}
	if r := x.f.Readable(x.f.Find("korek good zain")); !slices.Equal(r, []int64{x.f.ids[0], x.f.ids[2]}) {
		t.Fatalf("readable %v of %v", r, x.f.ids)
	}

	// Too few comments today to say anything; then 5% of them.
	x.day(0, 9_999, map[int]int64{0: 5_000})
	if j = x.judge(nil, nil); j.Loud != 0 || j.Changed != 0 {
		t.Fatalf("%+v", j)
	}
	x.day(0, 40_000, map[int]int64{0: 2_000})
	j = x.judge(nil, nil)
	x.states(map[string]int{NamePassed: 2, NameOver: 1}, j)
	if j.Loud != 1 || !slices.Equal(j.NewlyLoud, []NamePlace{{0, 0.05}}) || j.Changed != 0 || j.HeldBack != nil {
		t.Fatalf("a brand in a crisis: %+v", j)
	}
	if j = x.judge(nil, nil); j.Loud != 1 || j.NewlyLoud != nil {
		t.Fatalf("said twice: %+v", j)
	}
	x.day(0, 400_000, map[int]int64{0: 2_000})
	if j = x.judge(nil, nil); j.Loud != 0 {
		t.Fatalf("over again: %+v", j)
	}

	// A person's choices, by the first record's places, after a newer list
	// has moved the names.
	first := slices.Clone(x.f.ids)
	x.set("e2", "zain", "korek", "good")
	choice := func(place int) []NameChoice { return []NameChoice{{EventID: "e1", Place: place}} }
	j = x.judge(choice(1), choice(0))
	x.states(map[string]int{NamePassed: 1, NameReleased: 1, NameHeld: 1}, j)
	if r := x.f.Readable(x.f.Find("korek good zain")); !slices.Equal(r, []int64{first[2], first[1]}) { // by place in the newer list
		t.Fatalf("readable %v", r)
	}
	// Both ways: held back. Unknown ones are said.
	j = x.judge(choice(1), []NameChoice{{"e1", 1}, {"e1", 3}, {"other", 0}})
	x.states(map[string]int{NamePassed: 2, NameHeld: 1}, j)
	if len(j.Unknown) != 2 {
		t.Fatalf("%+v", j.Unknown)
	}
	// Taken back: judged by its counts again.
	x.states(map[string]int{NamePassed: 2, NameOver: 1}, x.judge(nil, nil))
}

// TestReadByNames: with a limit of 6 a day, new comments holding a name are
// read as brand as they come, at normal priority, until the name has had
// half of it while another one still can; the sample's are read as brand
// and take no part of it; a name held back reads nothing; without a limit
// nothing is read by the names.
func TestReadByNames(t *testing.T) {
	x := newNames(t, "korek", "zain", "good")
	x.exec(`UPDATE analysis.tracked_names SET state = CASE text WHEN 'good' THEN 'over' ELSE 'passed' END`)
	x.load()
	x.s.NamesLimit = 6
	at := x.now.Add(-time.Hour)

	korek := unsampled("fb:comment:k", 5, "korek is down", at)
	st := x.ingest(append(korek, unsampled("fb:comment:g", 1, "good morning", at)...)...)
	if st.NamesNew != 3 || st.Reads[core.ReadBrand] != 3 || st.NotSampled != 3 || st.Names != (NameTotals{6, 6, 6}) {
		t.Fatalf("%+v", st)
	}
	if n := x.count(`SELECT count(*) FROM analysis.content_items c JOIN analysis.analysis_queue q USING (content_id)
		WHERE c.read_reason = 'brand' AND q.priority = $1`, core.PriorityNormal); n != 3 {
		t.Fatalf("%d read as brand at normal priority", n)
	}
	// The two over its half wait; the everyday word doesn't.
	if n := x.count(`SELECT count(*) FROM analysis.tracked_name_waiting WHERE name_id = $1`, x.f.ids[0]); n != 2 ||
		x.count(`SELECT count(*) FROM analysis.tracked_name_waiting`) != 2 {
		t.Fatalf("%d waiting", n)
	}
	// Sent again: not new, not counted, still waiting.
	if st = x.ingest(korek[3], korek[4]); st.NamesNew != 0 || st.Names != (NameTotals{}) || st.NotSampled != 2 {
		t.Fatalf("again: %+v", st)
	}
	// Another name has its own half, also for a comment naming both; then
	// the day is full.
	if st = x.ingest(unsampled("fb:comment:z", 2, "zain or korek", at)...); st.NamesNew != 2 {
		t.Fatalf("zain: %+v", st)
	}
	if st = x.ingest(unsampled("fb:comment:y", 3, "zain", at)...); st.NamesNew != 1 || st.NotSampled != 2 {
		t.Fatalf("the day's limit: %+v", st)
	}
	_, in := outOfSample("fb:comment:s", 0.10, 1)
	if st = x.ingest(counted(comment(in, "zain", at, "u"), 0)); st.NamesNew != 0 || st.Reads[core.ReadBrand] != 1 || st.Names != (NameTotals{1, 1, 0}) {
		t.Fatalf("in the sample: %+v", st)
	}
	r, err := x.s.NamesReport(x.ctx, time.Now(), 7, 7)
	if err != nil || r.Reading.New != 6 || r.Reading.Held != 0 || r.Reading.Waiting != 4 {
		t.Fatalf("%+v %v", r.Reading, err)
	}

	x.s.NamesLimit = 0
	if st = x.ingest(unsampled("fb:comment:o", 2, "zain", at)...); st.NamesNew != 0 || st.NotSampled != 2 || st.Names != (NameTotals{2, 2, 2}) ||
		x.count(`SELECT count(*) FROM analysis.tracked_name_waiting`) != 4 {
		t.Fatalf("off: %+v", st)
	}
}

// TestReadHeldNames: the comments held unread over the last 30 days are
// searched once a name is read, in slices, and read newest first at
// background priority: a name past its half after the others, the room for
// the day's new ones left alone, however full the queue is. A new name has
// them searched again, for itself alone.
func TestReadHeldNames(t *testing.T) {
	old := nameSettle
	nameSettle = 0
	defer func() { nameSettle = old }()
	x := newNames(t, "korek", "zain", "good")
	x.s.NamesLimit = 0 // before the switch
	korek := unsampled("fb:comment:k", 4, "korek is down", x.now.Add(-48*time.Hour))
	zain := unsampled("fb:comment:z", 2, "zain", x.now.Add(-72*time.Hour))
	x.ingest(slices.Concat(korek, zain, unsampled("fb:comment:g", 2, "good", x.now.Add(-time.Hour)),
		unsampled("fb:comment:o", 2, "zain", x.now.AddDate(0, 0, -31)), unsampled("fb:comment:n", 3, "hello", x.now.Add(-time.Hour)))...)
	search := func(slice, looked, found int) {
		t.Helper()
		var got NameSearch
		for {
			r, err := x.s.SearchHeldNames(x.ctx, x.now, x.f, slice)
			if err != nil {
				t.Fatal(err)
			}
			got.Looked, got.Found = got.Looked+r.Looked, got.Found+r.Found
			if !r.More {
				break
			}
		}
		if got.Looked != looked || got.Found != found {
			t.Fatalf("%+v, want %d looked through and %d found", got, looked, found)
		}
	}
	read := func(want int) {
		t.Helper()
		run, err := x.s.ReadHeldNames(x.ctx, x.now, x.f, 100, x.plan)
		if err != nil || run.N != want || run.Read["facebook"][core.ReadBrand] != want {
			t.Fatalf("%+v %v, want %d", run, err, want)
		}
	}
	search(4, 0, 0) // no name is read yet

	x.s.NamesLimit = 6
	x.exec(`UPDATE analysis.tracked_names SET state = CASE text WHEN 'korek' THEN 'passed' WHEN 'zain' THEN 'trial' ELSE 'over' END,
		state_at = $1`, x.now)
	x.load()
	search(4, 11, 6)
	search(4, 0, 0) // once

	// A day like yesterday's is expected: 2 of korek, 9 (3 at most, half) of
	// zain; half of the day is left, so 3 of 6 are kept for them.
	x.day(1, 100, map[int]int64{0: 2, 1: 9, 2: 50})
	read(3)
	for i, want := range []string{"held", "brand/2", "brand/2", "brand/2"} {
		if got := x.read(korek[i].ContentID); got != want {
			t.Errorf("korek %d: %s, want %s", i, got, want)
		}
	}
	read(0) // no room beside the ones expected
	x.exec(`DELETE FROM analysis.tracked_name_daily WHERE day < $1::date`, x.s.DayStart(x.now).Format(time.DateOnly))
	// Room again: zain first, korek is past its half; then korek alone.
	read(2)
	if x.read(zain[0].ContentID) != "brand/2" || x.read(korek[0].ContentID) != "held" {
		t.Fatal("a name past its half came before the others")
	}
	// However many wait at their priority, as the sample's do for hours.
	x.exec(`INSERT INTO analysis.analysis_queue (content_id, route, created_at, lane, priority, reason)
		SELECT 'fill' || i, 'comment', now(), 'batch', 2, 'new' FROM generate_series(1, 5000) i`)
	read(1)
	if n := x.count(`SELECT count(*) FROM analysis.tracked_name_waiting`); n != 0 {
		t.Fatalf("%d still waiting", n)
	}
	if n := x.count(`SELECT read_held FROM analysis.tracked_name_totals WHERE day = $1::date`, time.Now().In(x.s.Loc).Format(time.DateOnly)); n != 6 {
		t.Fatalf("%d counted as read from those held", n)
	}

	// A person releases the everyday word: only it is searched for.
	x.s.NamesLimit = 100
	x.exec(`UPDATE analysis.tracked_names SET passed_at = now() WHERE state <> 'over'`)
	x.states(map[string]int{NamePassed: 2, NameReleased: 1}, x.judge([]NameChoice{{"e1", 2}}, nil))
	x.exec(`UPDATE analysis.tracked_names SET state_at = $1`, x.now.Add(-time.Minute))
	search(100, 11, 2)
	// It leaves the portal's list before they are read: they stay held.
	x.set("e2", "korek", "zain")
	read(0)
	if n := x.count(`SELECT count(*) FROM analysis.tracked_name_waiting`); n != 0 {
		t.Fatalf("%d wait for a name that is gone", n)
	}
	if n := x.count(`SELECT count(*) FROM analysis.comment_holds WHERE read_at IS NULL`); n != 7 {
		t.Fatalf("%d held", n)
	}
	// Off and on again: all are searched for again.
	if err := x.s.ForgetNameSearch(x.ctx); err != nil {
		t.Fatal(err)
	}
	search(100, 11, 0)
}

// TestNamesNoLookBack: with held_days 0 only what comes in from now on is read:
// what is held already isn't looked through, nor read when it is sent again. A
// comment over the day's limit still waits for its turn, and no longer than
// nameWaitDays.
func TestNamesNoLookBack(t *testing.T) {
	old := nameSettle
	nameSettle = 0
	defer func() { nameSettle = old }()
	x := newNames(t, "korek")
	x.s.NamesLimit, x.s.NamesHeldDays = 0, 0
	before := unsampled("fb:comment:b", 2, "korek", x.now.Add(-time.Hour))
	x.ingest(before...)
	x.exec(`UPDATE analysis.tracked_names SET state = 'passed', state_at = $1`, x.now.Add(-time.Hour))
	x.load()
	x.s.NamesLimit = 4
	if r, err := x.s.SearchHeldNames(x.ctx, x.now, x.f, 100); err != nil || r != (NameSearch{}) {
		t.Fatalf("searched: %+v %v", r, err)
	}
	waiting := func(want int64) {
		t.Helper()
		if n := x.count(`SELECT count(*) FROM analysis.tracked_name_waiting`); n != want {
			t.Fatalf("%d waiting, want %d", n, want)
		}
	}
	x.ingest(before...)
	waiting(0)
	came := unsampled("fb:comment:k", 4, "korek", x.now.AddDate(0, 0, -3))
	if st := x.ingest(came...); st.NamesNew != 2 {
		t.Fatalf("%+v", st)
	}
	waiting(2)
	r, err := x.s.NamesReport(x.ctx, time.Now(), 7, 7)
	if err != nil || r.Reading.Searching || r.Reading.OneOff != 0 || r.Reading.Waiting != 2 {
		t.Fatalf("%+v %v", r.Reading, err)
	}
	// The next day one has its turn; the other gets too old.
	x.exec(`UPDATE analysis.tracked_name_waiting SET created_at = $2 WHERE content_id = $1`, came[2].ContentID, x.now.AddDate(0, 0, -nameWaitDays))
	x.now = x.now.AddDate(0, 0, 1)
	run, err := x.s.ReadHeldNames(x.ctx, x.now, x.f, 100, x.plan)
	if err != nil || run.N != 1 || x.read(came[3].ContentID) != "brand/2" || x.read(came[2].ContentID) != "held" {
		t.Fatalf("%+v %v", run, err)
	}
	waiting(0)
	// Off: nothing is left waiting for a turn that doesn't come.
	x.exec(`INSERT INTO analysis.tracked_name_waiting (content_id, name_id, created_at) VALUES ('fb:comment:x', $1, now())`, x.f.ids[0])
	if err := x.s.ForgetNameSearch(x.ctx); err != nil {
		t.Fatal(err)
	}
	waiting(0)
}

// TestCountStoredNamesAgain: a set counted over too few stored comments is
// counted again later; one counted over enough isn't.
func TestCountStoredNamesAgain(t *testing.T) {
	x := newNames(t, "zain")
	at := x.now.Add(-time.Hour)
	count := func(want bool) {
		t.Helper()
		if _, done, err := x.s.CountStoredNames(x.ctx, x.f, 100); err != nil || done != want {
			t.Fatalf("counted %v %v, want %v", done, err, want)
		}
	}
	count(true)
	st, err := x.s.NameSetState(x.ctx)
	if err != nil || st.ToCount(st.CheckedAt.Add(nameRecount)) || !st.ToCount(st.CheckedAt.Add(nameRecount+time.Second)) {
		t.Fatalf("%+v %v", st, err)
	}
	x.ingest(unsampled("fb:comment:z", 2, "zain", at)...)
	count(false)
	x.exec(`UPDATE analysis.tracked_name_set SET checked_at = now() - interval '11 minutes'`)
	count(true)
	var got string
	if err := x.s.DB.QueryRow(x.ctx, `SELECT concat_ws(' ', s.checked, s.checked_held, n.checked, n.checked_named) FROM analysis.tracked_name_set s, analysis.tracked_names n`).
		Scan(&got); err != nil || got != "2 2 2 2" {
		t.Fatalf("%s %v", got, err)
	}
	r, err := x.s.NamesReport(x.ctx, x.now, 7, 7)
	if err != nil || r.Reading.OneOff != 2 {
		t.Fatalf("the switch would read %+v %v", r.Reading, err)
	}
	x.exec(`UPDATE analysis.tracked_name_set SET checked = $1, checked_at = now() - interval '1 day'`, NameMinComments)
	count(false)
}
