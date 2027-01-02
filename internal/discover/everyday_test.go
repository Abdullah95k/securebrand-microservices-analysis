package discover_test

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/discover"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestCompare: a term is counted by its plain words on both sides, in posts
// of its own script; a post from abroad that names one of the owner's
// keywords doesn't count against it, and an account where 1 in 10 do isn't
// from abroad.
func TestCompare(t *testing.T) {
	own := discover.NewMatcher([]discover.Keyword{{ID: "k", Group: "g", Spelling: "بغداد"}}, nil, nil)
	c := discover.NewCompare([]string{"#خبر_عاجل", "خبر عاجل", "عاجل", "المربد", "visa"}, own)
	for range 1200 {
		c.Add("هذا خبر عاجل من المربد", nil, "home", false)
		c.Add("خبر عاجل اليوم", nil, "away", true)
		c.Add("visa https://example.com/عاجل", nil, "home", false)
	}
	c.Add("بغداد المربد", nil, "away", true)        // names the owner's keyword
	c.Add("كلام", []string{"المربد"}, "away", true) // as a hashtag
	c.Add("المربد", nil, "small", true)             // too few posts to be from abroad
	for range 30 {
		c.Add("المربد بغداد", nil, "other", true) // names it always: not from abroad
	}
	by, accounts, posts := c.Result()
	if accounts != 1 || posts != 1201 || len(by) != 4 {
		t.Fatalf("accounts %d, posts %d, terms %d", accounts, posts, len(by))
	}
	if x := by["خبر عاجل"]; !x.Enough || x.Home != 1200 || x.Away != 1200 || x.AwayAccounts != 1 || x.Times < 0.9 || x.Times > 1.1 {
		t.Errorf("said everywhere: %+v", x)
	}
	if x := by["المربد"]; !x.Enough || x.Home != 1200 || x.Away != 1 || x.Times < 500 {
		t.Errorf("ours: %+v", x)
	}
	if x := by["visa"]; x.Enough || x.Home != 1200 {
		t.Errorf("no Latin posts from abroad: %+v", x)
	}

	rule := config.AnalysisEveryday{Times: 3, MinPosts: 5, MinAccounts: 2}
	for name, tc := range map[string]struct {
		x         discover.Compared
		was, want bool
	}{
		"said everywhere":     {discover.Compared{Away: 5, AwayAccounts: 2, Times: 2.9, Enough: true}, false, true},
		"at the line":         {discover.Compared{Away: 5, AwayAccounts: 2, Times: 3, Enough: true}, false, false},
		"too few posts":       {discover.Compared{Away: 4, AwayAccounts: 2, Times: 1, Enough: true}, false, false},
		"one account":         {discover.Compared{Away: 9, AwayAccounts: 1, Times: 1, Enough: true}, false, false},
		"stays until clear":   {discover.Compared{Away: 5, AwayAccounts: 2, Times: 4.4, Enough: true}, true, true},
		"clear":               {discover.Compared{Away: 5, AwayAccounts: 2, Times: 4.5, Enough: true}, true, false},
		"nothing to judge by": {discover.Compared{Away: 9, AwayAccounts: 9, Times: 1}, false, false},
		"and stays as it was": {discover.Compared{Times: 99}, true, true},
	} {
		if got := discover.Everyday(tc.x, tc.was, rule); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// TestEveryday runs the rule through the job with made-up posts: first it
// only counts, then it acts, then it is turned off again. An everyday word
// goes out as ambiguous, a pinned one doesn't, a new term waits to be
// compared, and a variant goes out again with its keyword's whole set.
func TestEveryday(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	testenv.VersionsFromOne(t, db)
	loc, _ := time.LoadLocation("Asia/Baghdad")
	s := store.New(db, loc)
	id := func(spelling string) string { return contracts.KeywordID("basra", "ar", spelling) }
	kid := id("البصرة")
	if _, err := s.SyncKeywords(ctx, []store.Keyword{{ID: kid, Keyword: "البصرة", Group: "basra", Language: "ar"}}); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, loc)
	day := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	at := time.Date(2026, 12, 19, 1, 0, 0, 0, loc)
	if err := s.EnsureMonths(ctx, at); err != nil {
		t.Fatal(err)
	}

	// Two variants: an everyday word and a good one.
	exec(`UPDATE analysis.keywords SET version = 1, expanded_at = now()`)
	exec(`INSERT INTO analysis.keyword_variants (keyword_id, variant_id, spelling, language, script, kind, confidence, ambiguous, first_version, last_version)
		VALUES ($1, $2, 'واسعة', 'ar', 'arabic', 'other', 0.9, false, 1, 1), ($1, $3, 'بصرتنا', 'ar', 'arabic', 'other', 0.9, false, 1, 1)`,
		kid, id("واسعة"), id("بصرتنا"))
	// Accounts: two tied to Iraq (one by its place, one by its audience), two
	// from abroad, one nobody can say anything about, and a client's page.
	exec(`INSERT INTO analysis.content_items (created_at, content_id, platform, kind, source_id, first_seen_at, last_seen_at, text, thread_id)
		SELECT $1::timestamptz + n * interval '1 second', 'fb:post:' || p || n, 'facebook', 'post', 'fb:page:' || p, now(), now(),
			CASE WHEN p < 3 THEN 'قرار الوزارة بصرتنا الفيحاء واسعة' WHEN p = 7 THEN 'الفيحاء' ELSE 'قرار الوزارة واسعة' END, 'fb:post:' || p || n
		FROM generate_series(1, 7) p, generate_series(1, 600) n`, at)
	exec(`INSERT INTO analysis.account_locations (account_id, platform, basis, country, confidence, signals, computed_at)
		VALUES ('fb:account:1', 'facebook', 1, 'IQ', 1, '{}', now())`)
	exec(`INSERT INTO analysis.content_items (created_at, content_id, platform, kind, source_id, first_seen_at, last_seen_at, text, thread_id)
		SELECT $1::timestamptz + n * interval '1 second', 'fb:comment:' || p || n, 'facebook', 'comment', 'fb:page:' || p, now(), now(), 'x', 'fb:post:' || p || '1'
		FROM unnest(ARRAY[2, 3, 4, 7]) p, generate_series(1, 60) n`, at)
	exec(`INSERT INTO analysis.analyses (created_at, content_id, version, is_current, purpose, platform, source_id, kind, route, lane, provider,
			model, prompt_version, taxonomy_version, schema_version, input_hash, analyzed_at, result, lang, dialect, sentiment, topics)
		SELECT created_at, content_id, 1, true, 'current', platform, source_id, kind, 'comment', 'batch', 'x', 'x', 'p', 't', 's', '\x00', now(), '{}',
			'ar', CASE source_id WHEN 'fb:page:2' THEN 'iraqi' ELSE 'egyptian' END, 'neutral', '{}' FROM analysis.content_items WHERE kind = 'comment'`)
	exec(`INSERT INTO analysis.portal_clients (client_id) VALUES ('c')`)
	exec(`INSERT INTO analysis.portal_sources (client_id, account_id, role, added_at) VALUES ('c', 'fb:account:7', 'own', now())`)
	exec(`INSERT INTO analysis.keyword_discovery_days (day, items, matched, groups, terms) VALUES ($1, 4, 4, 1, 1)`, day)
	// Terms the model accepted: an everyday one already active, the same
	// pinned in another form, a good one, and one a person blocked.
	for _, term := range []string{"قرار الوزارة", "الوزارة", "الفيحاء", "قرار"} {
		exec(`INSERT INTO analysis.discovered_keywords (grp, term, kind, source, spelling, items, authors, sources, evidence_day, last_matched_at,
				language, script, score, keyword_id, state, decision_id, decided_at, asked_items)
			VALUES ('basra', $1, 'phrase', 'phrase', $1, 9, 5, 2, $2, $3, 'ar', 'arabic', 0.7, $4, 'accepted', NULL, now(), 9)`, term, day, at, id(term))
	}
	exec(`INSERT INTO analysis.keyword_overrides (action, grp, term, spelling, language, by_whom)
		VALUES ('pin', 'basra', 'الوزارة', 'الوزارة', 'ar', 'x'), ('block', '', 'قرار', 'قرار', 'ar', 'x')`)
	accepted(t, exec)

	c, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg := c.Analysis.Keywords.Discover
	cfg.Enabled = true
	ents := entities.New(nil, nil, nil)
	j := &discover.Job{Store: s, Cfg: cfg, Entities: func() *entities.Registry { return ents }, Now: func() time.Time { return now }}
	// sent returns what the collectors were last told: each term's and
	// variant's ambiguous mark since the last call.
	sent := func() map[string]bool {
		t.Helper()
		rows, err := db.Query(ctx, `DELETE FROM analysis.outbox WHERE payload IS NOT NULL RETURNING topic, payload`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var topic string
			var payload []byte
			if err := rows.Scan(&topic, &payload); err != nil {
				t.Fatal(err)
			}
			switch topic {
			case "analysis.discovered_keywords.v1":
				var m analysisv1.DiscoveredKeyword
				if err := proto.Unmarshal(payload, &m); err != nil {
					t.Fatal(err)
				}
				out[m.GetSpelling()] = m.GetAmbiguous()
			case "analysis.keyword_variants.v1":
				var m analysisv1.KeywordVariants
				if err := proto.Unmarshal(payload, &m); err != nil {
					t.Fatal(err)
				}
				for _, v := range m.GetVariants() {
					out[v.GetSpelling()] = v.GetAmbiguous()
				}
			}
		}
		return out
	}
	is := func(when string, got, want map[string]bool) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %v, want %v", when, got, want)
		}
		for k, v := range want {
			if g, ok := got[k]; !ok || g != v {
				t.Fatalf("%s: %v, want %v", when, got, want)
			}
		}
	}

	// Off: as before.
	if _, err := j.Run(ctx); err != nil {
		t.Fatal(err)
	}
	is("off", sent(), map[string]bool{"قرار الوزارة": false, "الوزارة": false, "الفيحاء": false})

	// It only compares: nothing goes out.
	j.Cfg.Everyday.Enabled = true
	if _, err := j.Run(ctx); err != nil {
		t.Fatal(err)
	}
	is("only comparing", sent(), map[string]bool{})
	list, err := s.Comparisons(ctx, 5)
	if err != nil || len(list) != 1 {
		t.Fatalf("comparisons %+v (%v)", list, err)
	}
	if x := list[0]; x.HomeAccounts != 2 || x.AwayAccounts != 2 || x.HomePosts != 1200 || x.AwayPosts != 1200 || x.Terms != 4 || x.EverydayTerms != 3 ||
		x.Variants != 2 || x.EverydayVariants != 1 {
		t.Fatalf("compared %+v", x)
	}
	counts, err := s.ComparedCounts(ctx, 5, 2)
	if err != nil || len(counts) != 4 {
		t.Fatalf("counts %+v (%v)", counts, err)
	}
	for _, x := range counts {
		want := map[string][3]int{"terms, active": {2, 1, 1}, "terms, pinned": {1, 0, 1}, "terms, blocked by a person": {1, 0, 1}, "variants": {2, 1, 1}}[x.Kind]
		if x.Words != want[0] || x.Compared != want[0] || x.TooFew != want[1] || x.Everyday != want[2] || x.Out != 0 {
			t.Errorf("%+v, want %v", x, want)
		}
	}

	// It acts. A term accepted since waits until the next comparison.
	exec(`INSERT INTO analysis.discovered_keywords (grp, term, kind, source, spelling, items, authors, sources, evidence_day, last_matched_at,
			language, script, score, keyword_id, state, decision_id, decided_at, asked_items)
		VALUES ('basra', 'السيبة', 'phrase', 'phrase', 'السيبة', 9, 5, 2, $1, $2, 'ar', 'arabic', 0.7, $3, 'accepted', NULL, now(), 9)`, day, at, id("السيبة"))
	accepted(t, exec)
	j.Cfg.Everyday.Apply = true
	run, err := j.Run(ctx)
	if err != nil || run.Settled.Everyday != 1 || run.Settled.Waiting != 1 || run.Variants != 1 {
		t.Fatalf("acting %+v (%v)", run, err)
	}
	is("acting", sent(), map[string]bool{"قرار الوزارة": true, "واسعة": true, "بصرتنا": false})
	ids, err := s.EverydayKeywordIDs(ctx)
	if err != nil || len(ids) != 3 || !ids[id("قرار الوزارة")] || !ids[id("واسعة")] || !ids[id("قرار")] {
		t.Fatalf("keyword IDs that say nothing: %v (%v)", ids, err)
	}
	// Again: nothing new. The everyday variant no longer matches a post to
	// its group, and comments that name a client's brand are read as before.
	if run, err = j.Run(ctx); err != nil || run.Settled.Everyday != 0 || run.Variants != 0 {
		t.Fatalf("acting again %+v (%v)", run, err)
	}
	is("acting again", sent(), map[string]bool{})
	kws, err := s.DiscoveryKeywords(ctx)
	if err != nil || len(kws) != 3 {
		t.Fatalf("keywords %v (%v)", kws, err)
	}
	for _, k := range kws {
		if k.Ambiguous != (k.Spelling == "واسعة") {
			t.Errorf("matcher's keyword %+v", k)
		}
	}
	terms, err := s.CandidateKeywords(ctx)
	if err != nil || len(terms) != 3 {
		t.Fatalf("score's keywords %v (%v)", terms, err)
	}
	for _, k := range terms {
		if k.Ambiguous || k.Everyday != (k.Spelling == "واسعة") {
			t.Errorf("score's keyword %+v", k)
		}
	}

	// The next day's comparison lets the waiting term go out.
	now = now.AddDate(0, 0, 1)
	exec(`INSERT INTO analysis.keyword_discovery_days (day, items, matched, groups, terms) VALUES ($1, 4, 4, 1, 1)`, day.AddDate(0, 0, 1))
	if run, err = j.Run(ctx); err != nil || run.Settled.Waiting != 0 || run.Settled.Activated != 1 {
		t.Fatalf("next day %+v (%v)", run, err)
	}
	is("next day", sent(), map[string]bool{"السيبة": false})

	// Off: all as the model said.
	j.Cfg.Everyday = config.AnalysisEveryday{}
	if run, err = j.Run(ctx); err != nil || run.Settled.Everyday != 1 || run.Variants != 1 {
		t.Fatalf("off again %+v (%v)", run, err)
	}
	is("off again", sent(), map[string]bool{"قرار الوزارة": false, "واسعة": false, "بصرتنا": false})
}

// accepted gives every accepted term without one a model's decision.
func accepted(t *testing.T, exec func(string, ...any)) {
	t.Helper()
	exec(`WITH d AS (INSERT INTO analysis.discovered_keyword_decisions (grp, term, decision, accepted, relevance, items, authors, sources, model, prompt_version)
			SELECT grp, term, 'accept', true, 0.7, items, authors, sources, 'x', 'dk1' FROM analysis.discovered_keywords
			WHERE decision_id IS NULL RETURNING decision_id, grp, term)
		UPDATE analysis.discovered_keywords k SET decision_id = d.decision_id FROM d WHERE d.grp = k.grp AND d.term = k.term`)
}
