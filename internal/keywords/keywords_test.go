package keywords_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/keywords"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestParse: two or three columns, a byte-order mark, CRLF, comments and
// blank lines, read through contracts.ParseKeywordLine; the group is the
// third column or the keyword, through contracts.KeywordGroup (zain,
// zain-iraq, korek-telecom, a "k-" hash for اربيل); a script subtag is
// written as the contract does (ar-Latn); the same ID twice is kept once;
// a line without a keyword or language, or with a language that isn't a
// code, is left out by its line number and the rest is kept.
func TestParse(t *testing.T) {
	in := "\ufeff# the owner's list\r\nبغداد\tar\tbaghdad\r\n\nBaghdad\tEN\tBaghdad\nبَغداد\tar\tbaghdad\nZain  Iraq\ten\n  \nاربيل\tckb\n" +
		"Zain\ten\nbaghdad\tAR-LATN\tbaghdad\nكورك\tar\tKorek Telecom\nآسياسيل\tar\tasia_cell-1\n"
	got, skipped, err := keywords.Parse(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	erbil := contracts.KeywordGroup("اربيل")
	want := []store.Keyword{
		{ID: "baghdad:ar:بغداد", Keyword: "بغداد", Group: "baghdad", Language: "ar"},
		{ID: "baghdad:en:baghdad", Keyword: "Baghdad", Group: "baghdad", Language: "en"},
		{ID: "zain-iraq:en:zain iraq", Keyword: "Zain Iraq", Group: "zain-iraq", Language: "en"},
		{ID: contracts.KeywordID(erbil, "ckb", "اربيل"), Keyword: "اربيل", Group: erbil, Language: "ckb"},
		{ID: "zain:en:zain", Keyword: "Zain", Group: "zain", Language: "en"},
		{ID: "baghdad:ar-latn:baghdad", Keyword: "baghdad", Group: "baghdad", Language: "ar-Latn"},
		{ID: contracts.KeywordID("korek-telecom", "ar", "كورك"), Keyword: "كورك", Group: "korek-telecom", Language: "ar"},
		{ID: contracts.KeywordID("asia-cell-1", "ar", "آسياسيل"), Keyword: "آسياسيل", Group: "asia-cell-1", Language: "ar"},
	}
	if len(got) != len(want) || len(skipped) != 0 || !strings.HasPrefix(erbil, "k-") {
		t.Fatalf("got %+v, skipped %v", got, skipped)
	}
	for i := range want {
		if got[i] != want[i] || !contracts.ValidKeywordID(got[i].ID) {
			t.Fatalf("keyword %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	for _, bad := range []string{"سر\n", "\tar\n", "a\tarabic\n", "a\t\n", "\u064e\tar\n"} {
		list, skipped, err := keywords.Parse(strings.NewReader("ok\tar\n" + bad + "fine\ten\n"))
		if err != nil || len(list) != 2 || fmt.Sprint(skipped) != "[2]" {
			t.Fatalf("%q: %+v %v %v", bad, list, skipped, err)
		}
	}
	// A fourth column is the shared reader's to ignore.
	if list, _, err := keywords.Parse(strings.NewReader("a\tar\tb\tc\n")); err != nil || len(list) != 1 || list[0].Group != "b" {
		t.Fatalf("four columns: %+v %v", list, err)
	}
	if _, _, err := keywords.Load(filepath.Join(t.TempDir(), "none.tsv")); !errors.Is(err, keywords.ErrNoList) {
		t.Fatalf("missing file: %v", err)
	}
	if keywords.Language("ar-latn") != "ar-Latn" || keywords.Language("CKB") != "ckb" || keywords.Language("en-gb") != "en-gb" {
		t.Fatal("language tags")
	}
}

// scripted answers keyword requests: each keyword gets the variants set
// for it (by keyword text), or none; a keyword in skip is left out, and
// fail makes the request fail.
type scripted struct {
	mu       sync.Mutex
	variants map[string][]map[string]any
	skip     map[string]bool
	fail     error
	users    []string
}

func (s *scripted) Name() string { return "scripted" }

func (s *scripted) Complete(_ context.Context, req provider.Request) (*provider.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users = append(s.users, req.User)
	if s.fail != nil {
		return nil, s.fail
	}
	if req.SchemaName != "keyword_variants" || req.Model != "haiku" || req.MaxTokens != 4000 {
		return nil, errors.New("unexpected request")
	}
	var kws []struct{ ID, Keyword string }
	start, end := strings.Index(req.User, "<keywords>"), strings.LastIndex(req.User, "</keywords>")
	_ = json.Unmarshal([]byte(strings.TrimSpace(req.User[start+len("<keywords>"):end])), &kws)
	out := []map[string]any{}
	for _, k := range kws {
		if s.skip[k.Keyword] {
			continue
		}
		vs := s.variants[k.Keyword]
		if vs == nil {
			vs = []map[string]any{}
		}
		out = append(out, map[string]any{"id": k.ID, "variants": vs})
	}
	b, _ := json.Marshal(map[string]any{"keywords": out})
	return &provider.Response{ID: req.ID, Text: string(b), Model: req.Model, Usage: provider.Usage{InputTokens: 1000, OutputTokens: 2000}}, nil
}

func (s *scripted) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.users)
}

func variant(sp, lang, kind string, conf int) map[string]any {
	return map[string]any{"spelling": sp, "language": lang, "kind": kind, "ambiguous": false, "confidence": conf}
}

func setup(t *testing.T) (*store.Store, *keywords.Job, *scripted, string) {
	t.Helper()
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	testenv.VersionsFromOne(t, db)
	loc, _ := time.LoadLocation("Asia/Baghdad")
	st := store.New(db, loc)
	p := &scripted{variants: map[string][]map[string]any{
		"بغداد": {variant("Baghdad", "en", "other", 95), variant("#بغداد", "ar", "hashtag", 90), variant("بەغدا", "ckb", "kurdish", 80)},
		"زين":   {variant("zain", "ar", "arabizi", 70)},
	}, skip: map[string]bool{}}
	reg, _ := registry.New(nil)
	reg.Add("scripted", p, false, 0)
	file := filepath.Join(t.TempDir(), "keywords.tsv")
	j := &keywords.Job{Store: st, Providers: reg, Pricing: provider.Pricing{"haiku": {Input: 0.1, Output: 0.5}},
		Cfg: config.AnalysisKeywords{File: file, Every: time.Minute, PerRequest: 2, MaxVariants: 10,
			Route: config.Route{Provider: "scripted", Model: "haiku", MaxTokens: 4000}}}
	return st, j, p, file
}

func write(t *testing.T, file, body string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestJobKeepsVariants: a list not there yet, or empty, changes nothing
// (an emptied list unlists nothing); a new list is copied and every keyword runs, PerRequest at a time, each
// request recorded on the keywords route with its cost (and no keyword in
// the request log); an unchanged list runs nothing; a keyword that leaves
// the list is kept, unlisted, with its variants; a new one runs alone.
func TestJobKeepsVariants(t *testing.T) {
	st, j, p, file := setup(t)
	ctx := context.Background()
	if s, err := j.Run(ctx); err != nil || s.Requests != 0 || p.calls() != 0 {
		t.Fatalf("no list: %+v %v", s, err)
	}
	write(t, file, "# nothing yet\n")
	if s, err := j.Run(ctx); err != nil || s.Requests != 0 {
		t.Fatalf("empty list: %+v %v", s, err)
	}
	write(t, file, "بغداد\tar\tbaghdad\nزين\tar\tzain\nكورك\tar\tkorek\n")
	s, err := j.Run(ctx)
	if err != nil || s.Added != 3 || s.Requests != 2 || s.Expanded != 3 || s.Failed != 0 {
		t.Fatalf("first run: %+v %v", s, err)
	}
	vs, err := st.CurrentKeywordVariants(ctx, "baghdad:ar:بغداد")
	if err != nil || len(vs) != 3 || vs[0].Spelling != "Baghdad" || vs[0].ID != "baghdad:en:baghdad" || vs[2].Language != "ckb" || vs[1].Kind != "hashtag" {
		t.Fatalf("variants %+v %v", vs, err)
	}
	var reqs, items int
	var cost float64
	var refs string
	if err := st.DB.QueryRow(ctx, `SELECT count(*), sum(items), sum(cost_usd), string_agg(array_to_string(content_ids, ','), ',')
		FROM analysis.provider_requests WHERE route = 'keywords' AND status = 'done'`).Scan(&reqs, &items, &cost, &refs); err != nil {
		t.Fatal(err)
	}
	if reqs != 2 || items != 3 || cost <= 0 || strings.Contains(refs, "بغداد") {
		t.Fatalf("requests %d, items %d, cost %v, refs %q", reqs, items, cost, refs)
	}
	if s, err := j.Run(ctx); err != nil || s.Requests != 0 || s.Added+s.Unlisted+s.Relisted != 0 {
		t.Fatalf("unchanged list: %+v %v", s, err)
	}
	// A list emptied (a bootstrap rewriting it) unlists nothing.
	write(t, file, "\n")
	if s, err := j.Run(ctx); err != nil || s.Unlisted != 0 {
		t.Fatalf("emptied list: %+v %v", s, err)
	}
	if listed, _, err := st.KeywordCounts(ctx, "kw1"); err != nil || listed != 3 {
		t.Fatalf("emptied list: %d listed %v", listed, err)
	}
	write(t, file, "زين\tar\tzain\nكورك\tar\tkorek\nاسيا سيل\tar\tasiacell\nZain Iraq\tarabic\n")
	before := p.calls()
	s, err = j.Run(ctx)
	if err != nil || s.Added != 1 || s.Unlisted != 1 || s.Requests != 1 || s.Expanded != 1 || s.Skipped != 1 {
		t.Fatalf("changed list: %+v %v", s, err)
	}
	if last := p.users[before]; !strings.Contains(last, "اسيا سيل") || strings.Contains(last, "زين") {
		t.Fatalf("the new keyword ran with others: %s", last)
	}
	var listed bool
	var version int
	if err := st.DB.QueryRow(ctx, `SELECT listed, version FROM analysis.keywords WHERE keyword_id = 'baghdad:ar:بغداد'`).Scan(&listed, &version); err != nil || listed || version != 1 {
		t.Fatalf("unlisted keyword: listed %v version %d %v", listed, version, err)
	}
	if vs, _ := st.CurrentKeywordVariants(ctx, "baghdad:ar:بغداد"); len(vs) != 3 {
		t.Fatalf("an unlisted keyword lost its variants: %+v", vs)
	}
	// Back on the list: listed again, not run again (same input).
	write(t, file, "بغداد\tar\tbaghdad\nزين\tar\tzain\nكورك\tar\tkorek\nاسيا سيل\tar\tasiacell\n")
	if s, err := j.Run(ctx); err != nil || s.Relisted != 1 || s.Requests != 0 {
		t.Fatalf("relisted: %+v %v", s, err)
	}
}

// TestNoCredit: an account without credit is no failure of the keywords: they
// wait for the next run with every try.
func TestNoCredit(t *testing.T) {
	st, j, p, file := setup(t)
	ctx := context.Background()
	write(t, file, "بغداد\tar\tbaghdad\nزين\tar\tzain\n")
	p.fail = &provider.Error{Status: 400, NoCredit: true, Err: errors.New("credit balance is too low")}
	if s, err := j.Run(ctx); err != nil || s.Failed != 0 || s.Expanded != 0 {
		t.Fatalf("no credit: %+v %v", s, err)
	}
	var due int
	if err := st.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.keywords WHERE tries = 0 AND next_try_at IS NULL AND lease_until IS NULL`).Scan(&due); err != nil || due != 2 {
		t.Fatalf("%d of 2 due for the next run, %v", due, err)
	}
}

// TestJobFailures: a failed request counts a try for its keywords, which
// wait before the next run tries them; a keyword left out of the answer
// waits the same way while the others are stored; the budget defers the
// run without counting a try; a missing provider defers it too.
func TestJobFailures(t *testing.T) {
	st, j, p, file := setup(t)
	ctx := context.Background()
	// The fold writes ي as ی (contracts.FoldKeyword).
	zain := contracts.KeywordID("zain", "ar", "زين")
	write(t, file, "بغداد\tar\tbaghdad\nزين\tar\tzain\n")
	p.fail = &provider.Error{Status: 529, Retryable: true, Err: errors.New("overloaded")}
	if s, err := j.Run(ctx); err != nil || s.Requests != 1 || s.Failed != 2 || s.Expanded != 0 {
		t.Fatalf("failed request: %+v %v", s, err)
	}
	var tries, waiting int
	if err := st.DB.QueryRow(ctx, `SELECT sum(tries), count(*) FILTER (WHERE next_try_at > now() AND lease_until IS NULL) FROM analysis.keywords`).Scan(&tries, &waiting); err != nil || tries != 2 || waiting != 2 {
		t.Fatalf("tries %d waiting %d %v", tries, waiting, err)
	}
	p.fail = nil
	if s, err := j.Run(ctx); err != nil || s.Requests != 0 {
		t.Fatalf("waiting keywords ran: %+v %v", s, err)
	}
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.keywords SET next_try_at = NULL`); err != nil {
		t.Fatal(err)
	}
	p.skip["زين"] = true
	if s, err := j.Run(ctx); err != nil || s.Expanded != 1 || s.Failed != 1 {
		t.Fatalf("partial answer: %+v %v", s, err)
	}
	if err := st.DB.QueryRow(ctx, `SELECT tries FROM analysis.keywords WHERE keyword_id = $1`, zain).Scan(&tries); err != nil || tries != 2 {
		t.Fatalf("left-out keyword: tries %d %v", tries, err)
	}
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.keywords SET next_try_at = NULL`); err != nil {
		t.Fatal(err)
	}
	asked := 0
	j.Allow = func(_ context.Context, route string, est float64) (bool, error) {
		asked++
		if route != "keywords" || est <= 0 {
			t.Errorf("budget asked for %q at %v", route, est)
		}
		return false, nil
	}
	calls := p.calls()
	if s, err := j.Run(ctx); err != nil || s.Requests != 0 || asked != 1 || p.calls() != calls {
		t.Fatalf("over budget: %+v %v asked %d", s, err, asked)
	}
	if err := st.DB.QueryRow(ctx, `SELECT tries FROM analysis.keywords WHERE keyword_id = $1 AND lease_until IS NULL`, zain).Scan(&tries); err != nil || tries != 2 {
		t.Fatalf("budget counted a try or kept the lease: %d %v", tries, err)
	}
	j.Allow = nil
	j.Cfg.Route.Provider = "missing"
	if s, err := j.Run(ctx); err != nil || s.Requests != 0 {
		t.Fatalf("missing provider: %+v %v", s, err)
	}
	listed, pending, err := st.KeywordCounts(ctx, "kw1")
	if err != nil || listed != 2 || pending != 1 {
		t.Fatalf("counts listed %d pending %d %v", listed, pending, err)
	}
}

// TestVariantsKeepTheirHistory: a later run's variants become the current
// ones; a variant it no longer gives keeps its row and last version.
func TestVariantsKeepTheirHistory(t *testing.T) {
	st, _, _, _ := setup(t)
	ctx := context.Background()
	if _, err := st.SyncKeywords(ctx, []store.Keyword{{ID: "zain:ar:زين", Keyword: "زين", Group: "zain", Language: "ar"}}); err != nil {
		t.Fatal(err)
	}
	a := store.KeywordVariant{ID: "zain:ar:zain", Spelling: "zain", Language: "ar", Script: "latin", Kind: "arabizi", Confidence: 0.7}
	b := store.KeywordVariant{ID: "zain:ar:#زين", Spelling: "#زين", Language: "ar", Script: "arabic", Kind: "hashtag", Confidence: 0.9}
	c := store.KeywordVariant{ID: "zain:en:zain iraq", Spelling: "Zain Iraq", Language: "en", Script: "latin", Kind: "other", Confidence: 0.8}
	if v, err := st.WriteKeywordVariants(ctx, "kw1", "p", "m", map[string][]store.KeywordVariant{"zain:ar:زين": {a, b}}); err != nil || v["zain:ar:زين"] != 1 {
		t.Fatalf("first: %v %v", v, err)
	}
	if v, err := st.WriteKeywordVariants(ctx, "kw1", "p", "m", map[string][]store.KeywordVariant{"zain:ar:زين": {b, c}}); err != nil || v["zain:ar:زين"] != 2 {
		t.Fatalf("second: %v %v", v, err)
	}
	vs, err := st.CurrentKeywordVariants(ctx, "zain:ar:زين")
	if err != nil || len(vs) != 2 || vs[0].ID != b.ID || vs[1].ID != c.ID {
		t.Fatalf("current %+v %v", vs, err)
	}
	var first, last, rows int
	if err := st.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.keyword_variants), first_version, last_version
		FROM analysis.keyword_variants WHERE variant_id = $1`, a.ID).Scan(&rows, &first, &last); err != nil || rows != 3 || first != 1 || last != 1 {
		t.Fatalf("old variant: rows %d first %d last %d %v", rows, first, last, err)
	}
	if err := st.DB.QueryRow(ctx, `SELECT first_version, last_version FROM analysis.keyword_variants WHERE variant_id = $1`, b.ID).Scan(&first, &last); err != nil || first != 1 || last != 2 {
		t.Fatalf("kept variant: first %d last %d %v", first, last, err)
	}
}
