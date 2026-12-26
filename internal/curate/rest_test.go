package curate

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// TestRest: a topic that few of the newer texts carry leaves the list and
// keeps its name, its ID and its readings, nothing is published, and enough
// new proposals bring it back unasked. One used enough, a person's, one with
// a sub-topic on the list, one new on it and the file's stay.
func TestRest(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	st := store.New(db, time.UTC)
	tax, err := taxonomy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportTaxonomy(ctx, tax, "seed"); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureWindow(ctx, time.Now(), 2, 1); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(q string, args ...any) (n int) {
		t.Helper()
		if err := db.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	propose := func(en, parent string, times int) (id string) {
		t.Helper()
		for range times {
			ids, err := st.ResolveTopics(ctx, [][]core.TopicProposal{{{EN: en, Parent: parent}}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			id = ids[0][0]
		}
		return id
	}
	approve := func(id, note string) {
		t.Helper()
		if _, err := st.ApplyTopicDecisions(ctx, []store.TopicDecision{{ID: id, Action: "approve"}}, note); err != nil {
			t.Fatal(err)
		}
	}
	rare, used, hand, above, pictures, fresh := propose("Rare coins", "economy", 7), propose("Used cars", "economy", 1), propose("By hand", "economy", 1),
		propose("Farms", "economy", 1), propose("Posters", "economy", 1), propose("New shops", "economy", 1)
	approve(rare, "curation")
	approve(used, "curation")
	approve(hand, "owner approve")
	approve(above, "curation")
	approve(pictures, "curation")
	exec(`INSERT INTO analysis.topics (topic_id, parent_id, name_en, status, source, ord, approved_at) VALUES ($1, $2, 'Dates', 'active', 'model', 999, now())`, above+".dates", above)
	exec(`INSERT INTO analysis.topic_aliases (alias_key, topic_id, alias) VALUES ($1, $2, 'Dates')`, textnorm.TopicKey("Dates"), above+".dates")
	// They were decided a month ago, all but one.
	exec(`UPDATE analysis.topics SET approved_at = approved_at - interval '30 days', updated_at = updated_at - interval '30 days'`)
	exec(`UPDATE analysis.taxonomy_versions SET created_at = created_at - interval '30 days'`)
	approve(fresh, "curation")

	read := func(at time.Time, taken bool, n int, topics ...string) {
		t.Helper()
		for range n {
			id := "fb:comment:" + uuid.NewString()
			exec(`INSERT INTO analysis.analyses (created_at, content_id, version, is_current, purpose, platform, source_id, kind, route, lane, provider, model,
					prompt_version, taxonomy_version, schema_version, input_hash, analyzed_at, result, topics, taken_from)
				VALUES ($1, $2, 1, true, 'current', 'facebook', 'fb:page:1', 'comment', 'comment', 'batch', 'p', 'm', 'p5', 't1', 's5', '\x01', $1, '{}', $3, $4)`,
				at, id, topics, map[bool]*string{true: ptr("archive")}[taken])
		}
	}
	now := time.Now()
	read(now, false, 2, rare)
	read(now, true, 50, rare)                        // November's: no use
	read(now.Add(-25*24*time.Hour), false, 50, rare) // before the three weeks
	read(now, false, 12, used)
	for i := range 12 {
		exec(`INSERT INTO analysis.media_analyses (media_id, platform, kind, analyzed_at, provider, model, prompt_version, taxonomy_version, result)
			VALUES ($1, 'facebook', 'image', now(), 'p', 'm', 'p1', 't1', jsonb_build_object('topics', jsonb_build_array($2::text)))`, fmt.Sprint("m", i), pictures)
	}
	c := &Curator{Store: st, Cfg: config.AnalysisTopics{ApproveMinItems: 5, Curation: config.Route{Provider: "anthropic", Model: "m"},
		Rest: config.TopicsRest{After: 21 * 24 * time.Hour, MinShare: 0.001}}}
	list := func() *taxonomy.Taxonomy {
		t.Helper()
		l, err := st.LoadTaxonomy(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	rest := func() {
		t.Helper()
		if err := c.Rest(ctx); err != nil {
			t.Fatal(err)
		}
	}
	before, sent := list(), count(`SELECT count(*) FROM analysis.outbox`)

	// Nothing was read: nobody knows, so none rests.
	c.Cfg.Rest.Apply = true
	exec(`UPDATE analysis.media_analyses SET analyzed_at = analyzed_at - interval '30 days'`)
	if rest(); list().Version != before.Version {
		t.Fatal("topics rest although nothing was read")
	}
	exec(`UPDATE analysis.media_analyses SET analyzed_at = analyzed_at + interval '30 days'`)
	exec(`INSERT INTO analysis.provider_requests (request_id, route, lane, provider, model, items, status) VALUES (gen_random_uuid(), 'comment', 'batch', 'p', 'm', 9988, 'done')`)
	// 10,000 were read, so fewer than 10 is few. Counting changes nothing.
	c.Cfg.Rest.Apply = false
	if rest(); list().Version != before.Version {
		t.Fatal("counting changed the list")
	}
	u, err := st.TopicsUse(ctx, now.Add(-c.Cfg.Rest.After), 0.001)
	if ids, uses := u.Below(0.001); err != nil || u.Read != 10_000 || uses != 2 || !slices.Equal(sorted(ids), sorted([]string{rare, above + ".dates"})) {
		t.Fatalf("%v of %+v: %v", ids, u, err)
	}
	c.Cfg.Rest.Apply = true
	rest()
	after := list()
	for id, want := range map[string]bool{rare: false, above + ".dates": false, used: true, hand: true, above: true, pictures: true, fresh: true, "economy": true} {
		if after.Valid(id) != want {
			t.Errorf("%s on the list: %t", id, !want)
		}
	}
	if n := count(`SELECT count(*) FROM analysis.outbox`); n != sent || after.Len() != before.Len()-2 {
		t.Errorf("%d published, %d topics of %d", n-sent, after.Len(), before.Len())
	}
	if n := count(`SELECT count(*) FROM analysis.analyses WHERE topics @> ARRAY[$1]`, rare); n != 102 {
		t.Errorf("%d readings keep the topic, want 102", n)
	}
	if listed, resting, err := st.TopicsListed(ctx); err != nil || listed != after.Len() || resting != 2 {
		t.Errorf("%d listed, %d resting: %v", listed, resting, err)
	}

	// Its many readings don't bring it back, new proposals do.
	if v, err := c.Run(ctx); err != nil || v != "" {
		t.Fatalf("version %q %v", v, err)
	}
	if id := propose("rare coins", "economy", 5); id != rare {
		t.Fatalf("proposed again it is %s, was %s", id, rare)
	}
	if v, err := c.Run(ctx); err != nil || v == "" || !list().Valid(rare) {
		t.Fatalf("after 5 proposals: version %q, on the list %t, %v", v, list().Valid(rare), err)
	}
	// The next day: the one that has just come back stays, and the one above
	// the sub-topic that left may leave too. The sub-topic brings it along.
	rest()
	if l := list(); !l.Valid(rare) || l.Valid(above) || l.Len() != before.Len()-2 {
		t.Errorf("the next day: back %t, above %t, %d topics", l.Valid(rare), l.Valid(above), l.Len())
	}
	propose("Dates", above, 5)
	if _, err := c.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if l := list(); !l.Valid(above) || !l.Valid(above+".dates") {
		t.Errorf("proposed again: above %t, the sub-topic %t", l.Valid(above), l.Valid(above+".dates"))
	}
}

func ptr(s string) *string { return &s }

func sorted(s []string) []string { slices.Sort(s); return s }
