package discover_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/discover"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// judge answers discovered-term requests: each term (by its spelling) gets
// the answer set for it, in its own group unless one is set; a term with
// no answer is left out.
type judge struct {
	mu      sync.Mutex
	answers map[string]map[string]any
	users   []string
}

func (j *judge) Name() string { return "judge" }

func (j *judge) Complete(_ context.Context, req provider.Request) (*provider.Response, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.users = append(j.users, req.User)
	if req.SchemaName != "discovered_keywords" || req.Model != "haiku" || req.System != prompt.DiscoverSystem {
		return nil, errors.New("unexpected request")
	}
	var terms []struct{ ID, Term, Group string }
	start, end := strings.Index(req.User, "<terms>"), strings.LastIndex(req.User, "</terms>")
	_ = json.Unmarshal([]byte(strings.TrimSpace(req.User[start+len("<terms>"):end])), &terms)
	out := []map[string]any{}
	for _, t := range terms {
		a, ok := j.answers[t.Term]
		if !ok {
			continue
		}
		ans := map[string]any{"id": t.ID, "decision": "accept", "group": t.Group, "relevance": 0.9, "generic": false, "spam": false,
			"unsafe": false, "ambiguous": false, "language": "ar", "reason": "test"}
		for k, v := range a {
			ans[k] = v
		}
		out = append(out, ans)
	}
	b, _ := json.Marshal(map[string]any{"terms": out})
	return &provider.Response{ID: req.ID, Text: string(b), Model: req.Model, Usage: provider.Usage{InputTokens: 4000, OutputTokens: 1500}}, nil
}

func (j *judge) calls() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.users...)
}

// TestDiscoveryCheck runs the model check and the lifecycle on terms
// already found:
//   - accepted terms become active, the best MaxPerGroup of their group;
//     a generic, an unsafe and a low-relevance term are rejected; a term
//     the model puts in another group is accepted there; a term left out
//     of the answer is asked again later;
//   - extracts come from the items analysis reads, contact details masked,
//     never from a comment held unread; the request log holds no term;
//   - a block wins over the model (and frees a place in the cap), a pin
//     is active outside the cap, and an unpinned term goes to the model;
//   - terms with no match for 14 days expire, and come back without a
//     model call when items match them again;
//   - a rejected term whose items triple is asked again early; accepted
//     terms are checked again after 30 days;
//   - a budget reached defers the check.
func TestDiscoveryCheck(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	testenv.VersionsFromOne(t, db)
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
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, loc)
	latest := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	matchedAt := time.Date(2026, 12, 20, 0, 0, 0, 0, loc)
	at := time.Date(2026, 12, 19, 10, 0, 0, 0, loc)
	var items []*core.Item
	for i, text := range []string{"زين #زين_كاش عرض رائع", "زين #زين_كاش اتصل على 07701234567 الان", "زين #زين_كاش عرض رائع"} {
		items = append(items, &core.Item{ContentID: fmt.Sprintf("fb:post:%d", i), Platform: "facebook", Kind: core.KindPost,
			SourceID: "fb:page:1", CreatedAt: at.Add(time.Duration(i) * time.Minute), ObservedAt: at, Text: text,
			Status: core.StatusVisible, AuthorKey: []byte{byte(i + 1)}})
	}
	if _, err := s.Ingest(ctx, items, func(*core.Item) store.Plan {
		return store.Plan{Route: core.RoutePost, Lane: core.LaneBatch, Priority: core.PriorityNormal}
	}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO analysis.comment_holds (content_id, created_at, platform, post_id, source_id, author_key, observed_at, item)
		VALUES ('fb:comment:1', $1, 'facebook', 'fb:post:0', 'fb:page:3', '\x2a', $1, '{"Text": "زين #زين_كاش سر محفوظ", "Hashtags": null, "RemoveSpans": null}')`, at)
	exec(`INSERT INTO analysis.keyword_discovery_days (day, items, matched, groups, terms) VALUES ($1, 4, 4, 1, 1)`, latest)

	cash, pkg, offer := discover.HashtagKey("#زين_كاش"), discover.PhraseKey("باقة"), discover.HashtagKey("#عرض_زين")
	type cand struct {
		term, kind, spelling string
		items                int
	}
	for _, c := range []cand{{cash, "hashtag", "#زين_كاش", 30}, {pkg, "phrase", "باقة", 60}, {offer, "hashtag", "#عرض_زين", 10},
		{"مبروك", "phrase", "مبروك", 40}, {"علي حسن", "phrase", "علي حسن", 20}, {"اسياسيل كاش", "phrase", "اسياسيل كاش", 15},
		{"شي", "phrase", "شي", 15}, {"بعدين", "phrase", "بعدين", 15}} {
		exec(`INSERT INTO analysis.discovered_keywords (grp, term, kind, source, spelling, items, authors, sources, evidence_day, last_matched_at)
			VALUES ('zain-iraq', $1, $2, $2, $3, $4, 5, 2, $5, $6)`, c.term, c.kind, c.spelling, c.items, latest, matchedAt)
	}
	p := &judge{answers: map[string]map[string]any{
		"#زين_كاش":    {},
		"باقة":        {"relevance": 0.75},
		"#عرض_زين":    {"relevance": 0.8},
		"مبروك":       {"generic": true},
		"علي حسن":     {"unsafe": true},
		"اسياسيل كاش": {"group": "asiacell"},
		"شي":          {"relevance": 0.4},
	}}
	reg, _ := registry.New(nil)
	reg.Add("judge", p, false, 0)
	c, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg := c.Analysis.Keywords.Discover
	cfg.Enabled, cfg.MaxPerGroup, cfg.PerRequest, cfg.ExpireAfter = true, 2, 5, 14*24*time.Hour
	ents := entities.New([]entities.Entity{{ID: "zain-iraq", Name: "Zain Iraq", Type: "brand", Tracked: true}}, nil, nil)
	j := &discover.Job{Store: s, Cfg: cfg, Entities: func() *entities.Registry { return ents }, Now: func() time.Time { return now },
		Providers: reg, Pricing: provider.Pricing{"haiku": {Input: 1, Output: 5}},
		Route: config.Route{Provider: "judge", Model: "haiku", MaxTokens: 16000}}

	run, err := j.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if run.Days != 0 || run.Requests != 2 || run.Accepted != 4 || run.Rejected != 3 || run.Skipped != 1 || run.Settled.Activated != 3 {
		t.Fatalf("first pass %+v", run)
	}
	state := func(grp, term string) (string, string, float64) {
		t.Helper()
		var st string
		var kid *string
		var score *float64
		if err := db.QueryRow(ctx, `SELECT state, keyword_id, score FROM analysis.discovered_keywords WHERE grp = $1 AND term = $2`, grp, term).
			Scan(&st, &kid, &score); err != nil {
			t.Fatalf("%s %s: %v", grp, term, err)
		}
		k, sc := "", 0.0
		if kid != nil {
			k = *kid
		}
		if score != nil {
			sc = *score
		}
		return st, k, sc
	}
	// What went out on analysis.discovered_keywords.v1 since the last look:
	// each key's last record (nil for a tombstone), each passing the
	// contract's conformance checks. Every key's versions rise, and every
	// tombstone follows a last record that has already expired.
	var seen int64
	versions := map[string]uint32{}
	published := func() map[string]*analysisv1.DiscoveredKeyword {
		t.Helper()
		rows, err := db.Query(ctx, `SELECT id, key, type, payload FROM analysis.outbox WHERE topic = $1 AND id > $2 ORDER BY id`,
			topics.AnalysisDiscoveredKeywords, seen)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]*analysisv1.DiscoveredKeyword{}
		for rows.Next() {
			var key, typ string
			var b []byte
			if err := rows.Scan(&seen, &key, &typ, &b); err != nil {
				t.Fatal(err)
			}
			if typ != "securebrand.analysis.v1.DiscoveredKeyword" {
				t.Errorf("type %q", typ)
			}
			if b == nil {
				if m := out[key]; m == nil || m.GetPinned() || !m.GetExpiresAt().AsTime().Equal(m.GetDecidedAt().AsTime()) {
					t.Errorf("%s: tombstone not after an expired last record: %v", key, m)
				}
				out[key] = nil
				continue
			}
			m := &analysisv1.DiscoveredKeyword{}
			if err := proto.Unmarshal(b, m); err != nil {
				t.Fatal(err)
			}
			if err := conformance.DiscoveredKeyword(m, conformance.Options{Production: true}); err != nil {
				t.Errorf("%s: conformance: %v", key, err)
			}
			if m.GetKeywordId() != key {
				t.Errorf("record keyed %q holds %q", key, m.GetKeywordId())
			}
			if m.GetVersion() <= versions[key] {
				t.Errorf("%s: version %d after %d", key, m.GetVersion(), versions[key])
			}
			versions[key] = m.GetVersion()
			out[key] = m
		}
		return out
	}
	kidCash, kidPkg, kidOffer := contracts.KeywordID("zain-iraq", "ar", "#زين_كاش"), contracts.KeywordID("zain-iraq", "ar", "باقة"),
		contracts.KeywordID("zain-iraq", "ar", "#عرض_زين")
	kidMoved := contracts.KeywordID("asiacell", "ar", "اسياسيل كاش")
	got := published()
	if len(got) != 3 || got[kidCash] == nil || got[kidPkg] == nil || got[kidMoved] == nil {
		t.Fatalf("first pass published %v", keysOf(got))
	}
	if m := got[kidCash]; m.GetVersion() != 1 || m.GetSource() != analysisv1.DiscoverySource_DISCOVERY_SOURCE_HASHTAG ||
		m.GetPinned() || m.GetEvidence().GetItems() != 30 || m.GetSpelling() != "#زين_كاش" || m.GetGroup() != "zain-iraq" ||
		m.GetLanguage() != "ar" || !m.GetExpiresAt().AsTime().Equal(matchedAt.Add(14*24*time.Hour)) ||
		math.Abs(float64(m.GetScore())-0.9*(1-math.Exp(-1.5))) > 1e-4 || m.GetProvenance().GetModel() != "haiku" ||
		m.GetProvenance().GetProvider() != "judge" || m.GetProvenance().GetPromptVersion() != prompt.DiscoverPromptVersion {
		t.Errorf("hashtag's record: %v", m)
	}

	want := map[[2]string]string{
		{"zain-iraq", pkg}: "active", {"zain-iraq", cash}: "active", {"zain-iraq", offer}: "accepted",
		{"zain-iraq", "مبروك"}: "rejected", {"zain-iraq", "علي حسن"}: "rejected", {"zain-iraq", "شي"}: "rejected",
		{"zain-iraq", "اسياسيل كاش"}: "rejected", {"asiacell", "اسياسيل كاش"}: "active", {"zain-iraq", "بعدين"}: "candidate",
	}
	for k, w := range want {
		if st, _, _ := state(k[0], k[1]); st != w {
			t.Errorf("%s %q: %s, want %s", k[0], k[1], st, w)
		}
	}
	if _, kid, score := state("zain-iraq", cash); kid != contracts.KeywordID("zain-iraq", "ar", "#زين_كاش") ||
		math.Abs(score-0.9*(1-math.Exp(-1.5))) > 1e-4 {
		t.Errorf("hashtag: keyword ID %q, score %v", kid, score)
	}
	if _, kid, _ := state("asiacell", "اسياسيل كاش"); kid != contracts.KeywordID("asiacell", "ar", "اسياسيل كاش") {
		t.Errorf("moved term's keyword ID %q", kid)
	}
	var decisions, version int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM analysis.discovered_keyword_decisions`).Scan(&decisions); err != nil || decisions != 7 {
		t.Fatalf("%d decisions kept (%v)", decisions, err)
	}
	if err := db.QueryRow(ctx, `SELECT version FROM analysis.discovered_keywords WHERE grp = 'zain-iraq' AND term = $1`, cash).
		Scan(&version); err != nil || version != 1 {
		t.Fatalf("active term's version %d (%v)", version, err)
	}
	var reqs int
	var refs string
	if err := db.QueryRow(ctx, `SELECT count(*), string_agg(array_to_string(content_ids, ','), ',') FROM analysis.provider_requests
		WHERE route = 'keywords' AND status = 'done'`).Scan(&reqs, &refs); err != nil || reqs != 2 || strings.Contains(refs, "زين") ||
		!strings.Contains(refs, "discover:1") {
		t.Fatalf("%d requests, refs %q (%v)", reqs, refs, err)
	}
	users := p.calls()
	all := strings.Join(users, "\n")
	if !strings.Contains(all, "عرض رائع") || !strings.Contains(all, "[phone]") || strings.Contains(all, "07701234567") ||
		strings.Contains(all, "سر محفوظ") || !strings.Contains(all, "Zain Iraq") {
		t.Fatalf("extracts or groups wrong:\n%s", all)
	}
	if strings.Count(users[0], "عرض رائع") != 1 {
		t.Errorf("the same extract twice:\n%s", users[0])
	}

	// A pass with nothing due asks nothing, and rewrites no row.
	var touched, touchedAgain time.Time
	if err := db.QueryRow(ctx, `SELECT max(updated_at) FROM analysis.discovered_keywords`).Scan(&touched); err != nil {
		t.Fatal(err)
	}
	if again, err := j.Run(ctx); err != nil || again.Requests != 0 || again.Settled.Changed != 0 {
		t.Fatalf("second pass %+v (%v)", again, err)
	}
	if err := db.QueryRow(ctx, `SELECT max(updated_at) FROM analysis.discovered_keywords`).Scan(&touchedAgain); err != nil ||
		!touchedAgain.Equal(touched) {
		t.Fatalf("rows rewritten by a pass that changed nothing (%v)", err)
	}
	if got := published(); len(got) != 0 {
		t.Fatalf("a pass that changed nothing published %v", keysOf(got))
	}

	// A block wins and frees a place; a pin is active outside the cap.
	if _, err := s.AddKeywordOverride(ctx, store.Override{Group: "", Term: pkg, Spelling: "باقة", Kind: "phrase", Action: "block", By: "test"}); err != nil {
		t.Fatal(err)
	}
	pin := store.Override{Group: "zain-iraq", Term: discover.HashtagKey("#زين_الجديد"), Spelling: "#زين_الجديد", Kind: "hashtag",
		Action: "pin", By: "test", Language: "ar", Script: "arabic", KeywordID: contracts.KeywordID("zain-iraq", "ar", "#زين_الجديد")}
	if _, err := s.AddKeywordOverride(ctx, pin); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddKeywordOverride(ctx, pin); !errors.Is(err, store.ErrOverrideExists) {
		t.Fatalf("pinned twice: %v", err)
	}
	if _, err := s.AddKeywordOverride(ctx, store.Override{Group: "nowhere", Term: "x", Spelling: "x", Action: "pin", By: "test"}); !errors.Is(err, store.ErrNoGroup) {
		t.Fatalf("pin in an unknown group: %v", err)
	}
	if run, err = j.Run(ctx); err != nil || run.Requests != 0 || run.Settled.Blocked != 1 || run.Settled.Activated != 2 {
		t.Fatalf("after block and pin %+v (%v)", run, err)
	}
	for k, w := range map[[2]string]string{{"zain-iraq", pkg}: "blocked", {"zain-iraq", offer}: "active", {"zain-iraq", pin.Term}: "active"} {
		if st, _, _ := state(k[0], k[1]); st != w {
			t.Errorf("%q: %s, want %s", k[1], st, w)
		}
	}
	// The blocked term withdrawn (a tombstone); the freed place and the pin
	// published, the pin with no expiry and a person's full score.
	got = published()
	if m, ok := got[kidPkg]; !ok || m != nil || got[kidOffer] == nil || len(got) != 3 {
		t.Fatalf("after block and pin published %v", keysOf(got))
	}
	var pinnedAt time.Time
	if err := db.QueryRow(ctx, `SELECT created_at FROM analysis.keyword_overrides WHERE action = 'pin'`).Scan(&pinnedAt); err != nil {
		t.Fatal(err)
	}
	if m := got[pin.KeywordID]; m == nil || !m.GetPinned() || m.GetSource() != analysisv1.DiscoverySource_DISCOVERY_SOURCE_PINNED ||
		m.GetExpiresAt() != nil || m.GetScore() != 1 || !m.GetDecidedAt().AsTime().Equal(pinnedAt.UTC().Truncate(time.Microsecond)) ||
		m.GetVersion() != 1 || m.GetScript() != "arabic" {
		t.Errorf("pinned term's record: %v", m)
	}
	// Unpinned, the term goes to the model like any other.
	if ok, err := s.LiftKeywordOverride(ctx, store.Override{Group: "zain-iraq", Term: pin.Term, Action: "pin", By: "test"}); err != nil || !ok {
		t.Fatalf("unpin: %v %v", ok, err)
	}
	p.answers["#زين_الجديد"] = map[string]any{"relevance": 0.95}
	if run, err = j.Run(ctx); err != nil || run.Requests != 1 || run.Accepted != 1 {
		t.Fatalf("after unpin %+v (%v)", run, err)
	}

	// 15 days on, nothing matched: the accepted terms expire (the pinned
	// one, unpinned, too: its last match is unknown). A rejected term
	// whose items tripled is asked again early.
	now = now.AddDate(0, 0, 15)
	exec(`UPDATE analysis.discovered_keywords SET items = 120, evidence_day = $1 WHERE term = 'مبروك'`, j.Latest(now))
	if run, err = j.Run(ctx); err != nil || run.Requests != 1 || run.Rejected != 1 || run.Days != 8 {
		t.Fatalf("15 days on %+v (%v)", run, err)
	}
	for _, k := range [][2]string{{"zain-iraq", cash}, {"zain-iraq", offer}, {"asiacell", "اسياسيل كاش"}, {"zain-iraq", pin.Term}} {
		if st, _, _ := state(k[0], k[1]); st != "expired" {
			t.Errorf("%q: %s, want expired", k[1], st)
		}
	}
	// Every term the topic held is withdrawn by now.
	published()
	var live int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM analysis.discovered_keywords WHERE live`).Scan(&live); err != nil || live != 0 {
		t.Fatalf("%d terms still live after expiry (%v)", live, err)
	}
	var tombs int
	if err := db.QueryRow(ctx, `SELECT count(DISTINCT key) FROM analysis.outbox WHERE topic = $1 AND payload IS NULL`,
		topics.AnalysisDiscoveredKeywords).Scan(&tombs); err != nil || tombs != 5 {
		t.Fatalf("%d terms withdrawn, want 5 (%v)", tombs, err)
	}
	// Items match it again: back without a model call.
	exec(`UPDATE analysis.discovered_keywords SET last_matched_at = $1 WHERE grp = 'zain-iraq' AND term = $2`, now.Add(-time.Hour), cash)
	if run, err = j.Run(ctx); err != nil || run.Requests != 0 || run.Settled.Activated != 1 || run.Settled.Published != 1 {
		t.Fatalf("matched again %+v (%v)", run, err)
	}
	if got = published(); got[kidCash] == nil || got[kidCash].GetVersion() <= 1 {
		t.Fatalf("back: published %v", keysOf(got))
	}
	// 31 days after the first decisions: the active term is checked again.
	// The model now gives another language: the term keeps the one its
	// keyword ID holds, and its record still matches the ID.
	now = now.AddDate(0, 0, 16)
	p.answers["#زين_كاش"] = map[string]any{"language": "ckb"}
	exec(`UPDATE analysis.discovered_keywords SET last_matched_at = $1 WHERE grp = 'zain-iraq' AND term = $2`, now.Add(-time.Hour), cash)
	before := len(p.calls())
	if run, err = j.Run(ctx); err != nil || run.Requests != 1 || run.Accepted != 1 {
		t.Fatalf("recheck %+v (%v)", run, err)
	}
	var lang string
	if err := db.QueryRow(ctx, `SELECT language FROM analysis.discovered_keywords WHERE grp = 'zain-iraq' AND term = $1`, cash).
		Scan(&lang); err != nil || lang != "ar" {
		t.Fatalf("language after a recheck in another language: %q (%v)", lang, err)
	}
	if got = published(); got[kidCash] == nil || got[kidCash].GetLanguage() != "ar" {
		t.Fatalf("recheck published %v", keysOf(got))
	}
	if last := p.calls()[before]; !strings.Contains(last, "#زين_كاش") || strings.Contains(last, "مبروك") {
		t.Errorf("recheck asked:\n%s", last)
	}

	// The budget reached: deferred, nothing asked.
	exec(`UPDATE analysis.discovered_keywords SET next_ask_at = NULL WHERE term = 'بعدين'`)
	j.Allow = func(context.Context, string, float64) (bool, error) { return false, nil }
	before = len(p.calls())
	if run, err = j.Run(ctx); err != nil || run.Requests != 0 || run.Deferred != 1 || len(p.calls()) != before {
		t.Fatalf("budget reached %+v (%v)", run, err)
	}

	// No cap and 45 days (the defaults, D-095): every accepted term
	// matched in the last 45 days is active, the third of its group too.
	// With publishing off, the changes wait; on, they go out.
	if st, err := s.SettleDiscovered(ctx, now, store.Lifecycle{ExpireAfter: 45 * 24 * time.Hour}); err != nil || st.Activated < 2 ||
		st.Published != 0 {
		t.Fatalf("no cap %+v (%v)", st, err)
	}
	for _, k := range [][2]string{{"zain-iraq", cash}, {"zain-iraq", offer}, {"asiacell", "اسياسيل كاش"}} {
		if st, _, _ := state(k[0], k[1]); st != "active" {
			t.Errorf("no cap: %q %s", k[1], st)
		}
	}
	if got = published(); len(got) != 0 {
		t.Fatalf("published while off: %v", keysOf(got))
	}
	if st, err := s.SettleDiscovered(ctx, now, store.Lifecycle{ExpireAfter: 45 * 24 * time.Hour, Publish: true}); err != nil ||
		st.Changed != 0 || st.Published < 2 {
		t.Fatalf("publishing on %+v (%v)", st, err)
	}
	if got = published(); got[kidOffer] == nil || got[kidMoved] == nil {
		t.Fatalf("publishing on: %v", keysOf(got))
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestSnippet: tagged accounts, links and contact details are masked; a
// long text is cut to n runes around the term.
func TestSnippet(t *testing.T) {
	text := "Sara Ahmed شوفوا العرض https://x.co/a اتصلوا 07701234567 او a@b.com"
	got := discover.Snippet(text, []textnorm.Span{{Start: 0, End: len("Sara Ahmed")}}, "العرض", 200)
	if strings.Contains(got, "Sara") || strings.Contains(got, "https") || !strings.Contains(got, "[phone]") || !strings.Contains(got, "[email]") {
		t.Fatalf("masked: %q", got)
	}
	long := strings.Repeat("كلام عادي ", 60) + "#زين_كاش " + strings.Repeat("نهاية ", 40)
	got = discover.Snippet(long, nil, "#زين_كاش", 100)
	if !strings.Contains(got, "زين_كاش") || len([]rune(got)) > 103 || !strings.HasPrefix(got, "…") {
		t.Fatalf("long: %q (%d runes)", got, len([]rune(got)))
	}
	if s := discover.Score(0.9, 0); s != 0 || discover.Score(1, 1000) < 0.99 {
		t.Fatal("score")
	}
	if !discover.Accepted(prompt.DiscoverDecision{Accept: true, Relevance: 0.7}, 0.7) ||
		discover.Accepted(prompt.DiscoverDecision{Accept: true, Relevance: 0.9, Spam: true}, 0.7) {
		t.Fatal("accepted")
	}
}
