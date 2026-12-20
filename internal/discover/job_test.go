package discover_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/discover"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// TestDiscoveryJob counts eight days of items and checks the candidates
// of the last one:
//   - a hashtag and a phrase with 5 items or more in all (D-095), the
//     phrase much more common in the group's items;
//   - a hashtag seen once a day on 5 days: 5 in all, no window (D-095);
//   - a phrase new on the last day (rising), with a held D-093 comment
//     among its items;
//   - an entity approved this week, named in 5 of the group's items;
//   - left out: the owner's keyword, a common word (no lift), a blocked
//     term, a tagged person's name (never counted), and a name in only 3
//     items;
//   - an item matched only by its analysis's mention of the group's
//     tracked entity counts as matched.
//
// A second pass counts nothing; the next day's pass counts that day only
// and keeps every row.
func TestDiscoveryJob(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("Asia/Baghdad")
	s := store.New(db, loc)
	if _, err := s.SyncKeywords(ctx, []store.Keyword{
		{ID: "zain-iraq:ar:زين", Keyword: "زين", Group: "zain-iraq", Language: "ar"},
		{ID: "asiacell:ar:اسياسيل", Keyword: "اسياسيل", Group: "asiacell", Language: "ar"},
	}); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO analysis.keyword_variants (keyword_id, variant_id, spelling, language, script, kind, confidence, first_version, last_version)
		VALUES ('zain-iraq:ar:زين', 'v1', 'zain', 'ar-Latn', 'latin', 'arabizi', 0.9, 0, 0)`)
	exec(`INSERT INTO analysis.entities (entity_id, name, type) VALUES ('fastlink', 'Fastlink', 'brand'), ('someone', 'Ali Hassan', 'person_private')`)
	exec(`INSERT INTO analysis.entity_aliases (alias_norm, entity_id, alias, source) VALUES ('فاست لينك', 'fastlink', 'فاست لينك', 'discovered'),
		('علي حسن', 'someone', 'علي حسن', 'discovered')`)
	exec(`INSERT INTO analysis.entity_candidates (norm, type, surface, status, resolved_entity_id, resolved_at)
		VALUES ('fastlink', 'brand', 'Fastlink', 'accepted', 'fastlink', now()), ('ali hassan', 'person_private', 'Ali Hassan', 'accepted', 'someone', now())`)
	exec(`INSERT INTO analysis.keyword_overrides (term, spelling, action, by_whom) VALUES ('الانترنت', 'الانترنت', 'block', 'test')`)

	day := func(i int) time.Time { return time.Date(2026, 12, 12+i, 10, 0, 0, 0, loc) }
	n := 0
	var items []*core.Item
	post := func(at time.Time, text, source string, author byte) *core.Item {
		n++
		it := &core.Item{ContentID: fmt.Sprintf("fb:post:%d", n), Platform: "facebook", Kind: core.KindPost, SourceID: source,
			CreatedAt: at.Add(time.Duration(n) * time.Second), ObservedAt: at, Text: text, Status: core.StatusVisible, AuthorKey: []byte{author}}
		items = append(items, it)
		return it
	}
	const tagged = "Sara Ahmed"
	for d := 3; d <= 7; d++ {
		for k := 0; k < 3; k++ {
			it := post(day(d), tagged+" زين باقة الانترنت #زين_كاش اليوم", []string{"fb:page:1", "fb:page:2"}[k%2], byte(1+(d*3+k)%5))
			it.RemoveSpans = []textnorm.Span{{Start: 0, End: len(tagged)}}
		}
		for k := 0; k < 20; k++ {
			post(day(d), "اليوم الطقس حار جدا في بغداد", "fb:page:9", byte(50+k))
		}
	}
	for k := 0; k < 10; k++ {
		post(day(7), "زين عرض الشتاء", []string{"fb:page:1", "fb:page:2", "fb:page:3"}[k%3], byte(20+k))
	}
	// More of the day's other news, so the group is not half the day (its
	// share bounds a term's lift).
	for k := 0; k < 20; k++ {
		post(day(7), "مباراة كرة القدم في البصرة", "fb:page:8", byte(80+k))
	}
	for _, d := range []int{6, 7, 7} {
		post(day(d), "زين مع فاست لينك و علي حسن", "fb:page:4", 30)
	}
	for _, d := range []int{4, 5} {
		post(day(d), "زين مع فاست لينك", "fb:page:4", 31)
	}
	for d := 3; d <= 7; d++ {
		post(day(d), "زين #كاش_باك", "fb:page:6", byte(60+d))
	}
	mention := post(day(7), "خبر بلا اسم", "fb:page:5", 40)
	if _, err := s.Ingest(ctx, items, func(*core.Item) store.Plan {
		return store.Plan{Route: core.RoutePost, Lane: core.LaneBatch, Priority: core.PriorityNormal}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteResults(ctx, []store.ItemResult{{Item: *mention, Route: core.RoutePost, InputHash: mention.InputHash(),
		Result: core.Result{Sentiment: "neutral", Entities: []core.Entity{{ID: "zain-iraq", Name: "Zain", Type: "brand", Sentiment: "neutral"}}},
		Prov:   core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}}}, store.RequestOutcome{}); err != nil {
		t.Fatal(err)
	}
	// A comment held unread (D-093) on the last day.
	exec(`INSERT INTO analysis.comment_holds (content_id, created_at, platform, post_id, source_id, author_key, observed_at, item)
		VALUES ('fb:comment:1', $1, 'facebook', 'fb:post:1', 'fb:page:3', '\x2a', $1, '{"Text": "زين عرض الشتاء", "Hashtags": null, "RemoveSpans": null}')`, day(7))

	c, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg := c.Analysis.Keywords.Discover
	cfg.Enabled = true
	reg := entities.New([]entities.Entity{{ID: "zain-iraq", Name: "Zain Iraq", Type: "brand", Tracked: true}}, nil, nil)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, loc)
	j := &discover.Job{Store: s, Cfg: cfg, Entities: func() *entities.Registry { return reg }, Now: func() time.Time { return now }}
	if got := j.Latest(now); !got.Equal(time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("latest day %v", got)
	}
	run, err := j.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 15 + 100 + 10 + 20 + 5 + 5 + 1 posts and the held comment; matched:
	// 15 + 10 + 5 + 5 + the mention + the held comment.
	if run.Days != 8 || run.Items != 157 || run.Matched != 37 {
		t.Fatalf("run %+v", run)
	}
	var matched7, held int
	if err := db.QueryRow(ctx, `SELECT items FROM analysis.keyword_group_daily WHERE day = '2026-12-19' AND grp = 'zain-iraq'`).Scan(&matched7); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `SELECT items FROM analysis.keyword_term_daily WHERE day = '2026-12-19' AND grp = 'zain-iraq' AND term = 'عرض الشتاء'`).
		Scan(&held); err != nil {
		t.Fatal(err)
	}
	if matched7 != 3+10+2+1+1+1 || held != 11 {
		t.Fatalf("last day: %d matched, winter offer in %d items", matched7, held)
	}
	var names int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM analysis.keyword_term_daily WHERE term LIKE '%sara%' OR term LIKE '%ahmed%' OR term = 'ali hassan'`).
		Scan(&names); err != nil || names != 0 {
		t.Fatalf("%d rows hold a person's name (%v)", names, err)
	}

	got := map[string]string{}
	rows, err := db.Query(ctx, `SELECT term, source, state, entity_id, items, authors, sources FROM analysis.discovered_keywords WHERE grp = 'zain-iraq'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var term, source, state, entity string
		var it, au, so int
		if err := rows.Scan(&term, &source, &state, &entity, &it, &au, &so); err != nil {
			t.Fatal(err)
		}
		if state != "candidate" {
			t.Errorf("%q in state %s", term, state)
		}
		got[term] = source
		if term == "fastlink" && entity != "fastlink" {
			t.Errorf("entity candidate tied to %q", entity)
		}
		if term == "#زين_كاش" && (it != 15 || au < 5 || so != 10) {
			t.Errorf("hashtag evidence: %d items, %d authors, %d sources", it, au, so)
		}
	}
	rows.Close()
	var total, totalDays int
	if err := db.QueryRow(ctx, `SELECT items, days FROM analysis.keyword_term_totals WHERE grp = 'zain-iraq' AND term = '#كاش_باك'`).
		Scan(&total, &totalDays); err != nil || total != 5 || totalDays != 5 {
		t.Fatalf("running total of a hashtag seen once a day: %d items on %d days (%v)", total, totalDays, err)
	}
	want := map[string]string{"#زين_كاش": "hashtag", "#كاش_باك": "hashtag", "باقه": "phrase", "باقه الانترنت": "phrase",
		"عرض الشتاء": "rising", "fastlink": "entity", "فاست لينك": "phrase", "فاست": "phrase", "لينك": "phrase"}
	for term, source := range want {
		if got[term] != source {
			t.Errorf("candidate %q: source %q, want %q (all: %v)", term, got[term], source, got)
		}
	}
	for _, term := range []string{"زين", "zain", "زين باقه", "زين عرض الشتاء", "اليوم", "الانترنت", "علي حسن", "علي", "sara ahmed", "ali hassan"} {
		if _, ok := got[term]; ok {
			t.Errorf("%q should not be a candidate", term)
		}
	}
	var private int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM analysis.discovered_keywords WHERE entity_id = 'someone'`).Scan(&private); err != nil || private != 0 {
		t.Fatalf("a private person's entity is a candidate (%v)", err)
	}
	var other int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM analysis.discovered_keywords WHERE grp <> 'zain-iraq'`).Scan(&other); err != nil || other != 0 {
		t.Fatalf("%d candidates in other groups (%v)", other, err)
	}

	again, err := j.Run(ctx)
	if err != nil || again.Days != 0 || again.Added != 0 {
		t.Fatalf("second pass %+v (%v)", again, err)
	}
	before := len(got)
	now = now.AddDate(0, 0, 1)
	next, err := j.Run(ctx)
	if err != nil || next.Days != 1 || next.Items != 0 || next.Added != 0 {
		t.Fatalf("next day %+v (%v)", next, err)
	}
	var kept, days int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM analysis.discovered_keywords WHERE grp = 'zain-iraq'`).Scan(&kept); err != nil || kept != before {
		t.Fatalf("%d terms kept, had %d (%v)", kept, before, err)
	}
	if err := db.QueryRow(ctx, `SELECT count(*) FROM analysis.keyword_discovery_days`).Scan(&days); err != nil || days != 9 {
		t.Fatalf("%d days counted (%v)", days, err)
	}
	counts, err := s.DiscoveredCounts(ctx)
	if err != nil || len(counts) != 1 || counts[0].Group != "zain-iraq" || counts[0].State != "candidate" || counts[0].N != before {
		t.Fatalf("counts %+v (%v)", counts, err)
	}
}

// TestDiscoveryWaitsForTheList: without the owner's list nothing is
// counted, and the job says it waits.
func TestDiscoveryWaitsForTheList(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	s := store.New(db, time.UTC)
	c, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	j := &discover.Job{Store: s, Cfg: c.Analysis.Keywords.Discover}
	run, err := j.Run(ctx)
	if err != nil || !run.Waiting || run.Days != 0 {
		t.Fatalf("run %+v (%v)", run, err)
	}
}
