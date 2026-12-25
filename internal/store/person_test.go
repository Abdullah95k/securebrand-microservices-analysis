package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/bots"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// codeItem is a comment written under a Facebook code ("" for no handle).
func codeItem(id, code, handle, text string, at time.Time) *core.Item {
	author := "fb:account:" + code
	it := erItem("fb:comment:"+id, core.KindComment, "fb:account:7", author, at)
	it.Platform, it.Text = "facebook", text
	it.Accounts = []core.Account{{ID: author, Platform: "facebook", Handle: handle, DisplayName: "اسم"}}
	return it
}

// TestBotsCountPeopleNotCodes: a Facebook writer has another code every
// day; the bot score counts them by their handle, and leaves out a writer
// who has only a code.
func TestBotsCountPeopleNotCodes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Hour)
	const text = "اربح جوال ايفون مجانا ادخل على الرابط الان وسجل رقمك"
	const shared = "هذا المنتج افضل من كل المنتجات الثانية جربوه وما راح تندمون"
	var items []*core.Item
	add := func(it *core.Item, thread int) {
		it.ThreadID = fmt.Sprintf("fb:post:%d", thread)
		it.ParentID = it.ThreadID
		items = append(items, it)
	}
	for i := range 40 {
		handle := "Win.Phone"
		if i%2 == 1 {
			handle = "win.phone"
		}
		at := base.Add(time.Duration(i) * time.Minute)
		// The bot, a new code for each comment, and somebody just as busy
		// who has no handle.
		add(codeItem(fmt.Sprintf("h%d", i), fmt.Sprintf("pfbidH%d", i), handle, text, at), i%5)
		add(codeItem(fmt.Sprintf("c%d", i), fmt.Sprintf("pfbidC%d", i), "", text, at), i%5)
	}
	// One text by two people and by four codes without a handle: not by
	// five people.
	for i := range 6 {
		for k := range 2 {
			it := codeItem(fmt.Sprintf("s%d-%d", i, k), fmt.Sprintf("pfbidS%d", i), "", shared, base.Add(time.Duration(5+i)*time.Hour+time.Duration(k)*time.Minute))
			if i < 2 {
				it.AuthorID = fmt.Sprintf("fb:account:80%d", i)
				it.AuthorKey, it.Accounts = []byte(it.AuthorID), nil
			}
			add(it, 10+k)
		}
	}
	if _, err := s.Ingest(ctx, items, plan); err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Text == text {
			write(t, s, it, core.Result{Spam: true})
		}
	}
	// A code without a handle, flagged as a person before.
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.authors (platform, author_key, score, level) VALUES ('facebook', $1, 80, 'likely')`,
		[]byte("fb:account:pfbidC0")); err != nil {
		t.Fatal(err)
	}
	th := bots.Thresholds{Suspected: 45, Likely: 70, MinItems: 10}
	score := func() BotRun {
		t.Helper()
		run, err := s.ScoreAuthors(ctx, 30*24*time.Hour, 5, 5, func(a core.AuthorSignals) (int, string, []string) { return bots.Score(a, th) })
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	if run := score(); run.Scored != 1 || run.Flagged != 1 || run.Changed != 2 {
		t.Fatalf("run %+v; want one person scored and flagged, and the old flag cleared", run)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.authors WHERE bot = 'likely' AND items = 40 AND encode(author_key, 'escape') LIKE 'fb:account:pfbidH%'`); n != 40 {
		t.Fatalf("%d of the bot's 40 codes flagged", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.authors WHERE bot IS NOT NULL AND encode(author_key, 'escape') NOT LIKE 'fb:account:pfbidH%'`); n != 0 {
		t.Fatalf("%d others flagged", n)
	}
	flags := map[string]string{}
	for _, f := range outboxOf(t, s, topics.AnalysisAuthor, func() *analysisv1.AuthorFlag { return &analysisv1.AuthorFlag{} }) {
		flags[f.AuthorId] = f.Bot
	}
	if len(flags) != 41 || flags["fb:account:pfbidH39"] != bots.Likely || flags["fb:account:pfbidC0"] != "" {
		t.Fatalf("%d flags sent; want the bot's 40 codes and the cleared one", len(flags))
	}
	if _, err := s.RecomputeDirtyDays(ctx, 50, 0); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT coalesce(sum(bot_items), 0) FROM analysis.rollup_source_daily`); n != 40 {
		t.Fatalf("bot items %d, want 40", n)
	}
	if run := score(); run.Changed != 0 {
		t.Fatalf("second run %+v", run)
	}
	// The team's decision on one code holds for the person, and for a code
	// that comes later.
	if err := s.OverrideAuthor(ctx, "facebook", []byte("fb:account:pfbidH3"), "human", "Tester", ""); err != nil {
		t.Fatal(err)
	}
	later := codeItem("h40", "pfbidH40", "win.phone", text, base.Add(time.Hour))
	later.ThreadID, later.ParentID = "fb:post:1", "fb:post:1"
	if _, err := s.Ingest(ctx, []*core.Item{later}, plan); err != nil {
		t.Fatal(err)
	}
	if run := score(); run.Flagged != 0 || run.Changed != 1 {
		t.Fatalf("run after the decision %+v", run)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.authors WHERE override = 'human' AND bot IS NULL`); n != 41 {
		t.Fatalf("the decision holds for %d codes, want 41", n)
	}
	// Taken back, the score counts again.
	if err := s.OverrideAuthor(ctx, "facebook", []byte("fb:account:pfbidH3"), "", "Tester", ""); err != nil {
		t.Fatal(err)
	}
	if run := score(); run.Flagged != 1 {
		t.Fatalf("run after the decision was taken back %+v", run)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.authors WHERE override IS NULL AND bot = 'likely'`); n != 41 {
		t.Fatalf("%d codes flagged again, want 41", n)
	}
}

// TestDiscoveryCountsPeopleNotCodes: the keyword discovery counts a
// Facebook writer once whatever their code, stored or held.
func TestDiscoveryCountsPeopleNotCodes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour)
	one, two := codeItem("1", "pfbidA", "Some.One", "نص اول", at), codeItem("2", "pfbidB", "some.one", "نص ثاني", at)
	none := codeItem("3", "pfbidC", "", "نص ثالث", at)
	number := erItem("fb:comment:4", core.KindComment, "fb:account:7", "fb:account:42", at)
	number.Platform, number.Text = "facebook", "نص رابع"
	if _, err := s.Ingest(ctx, []*core.Item{one, two, none, number}, plan); err != nil {
		t.Fatal(err)
	}
	held, heldNone := codeItem("5", "pfbidD", "SOME.ONE", "نص خامس", at), codeItem("6", "pfbidE", "", "نص سادس", at)
	for _, it := range []*core.Item{held, heldNone} {
		it.ThreadID, it.ParentID, it.ObservedAt = "fb:post:1", "fb:post:1", at
		b := &pgx.Batch{}
		if err := queueHold(b, it, false); err != nil {
			t.Fatal(err)
		}
		if err := s.DB.SendBatch(ctx, b).Close(); err != nil {
			t.Fatal(err)
		}
	}
	got := map[string]string{}
	if err := s.ScanDiscoveryItems(ctx, at.Add(-time.Hour), at.Add(time.Hour), nil, func(it DiscoveryItem) error {
		got[it.Text] = string(it.Author)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	person := handleID(contracts.FacebookHandleSHA256("some.one"))
	want := []string{person, person, "", "fb:account:42", person, ""}
	var have []string
	for _, text := range []string{"نص اول", "نص ثاني", "نص ثالث", "نص رابع", "نص خامس", "نص سادس"} {
		have = append(have, got[text])
	}
	if len(got) != 6 || !slices.Equal(have, want) {
		t.Fatalf("authors %q, want %q", have, want)
	}
}

// TestAudienceCountsPeopleNotCodes: the comment network keeps a Facebook
// commenter under their handle whatever their code, and the audience mix
// counts them once. A code without a handle counts for its comments only.
// Places are kept for the person, and none goes out for a code; a record
// sent before stays. An erasure takes the person's rows along.
func TestAudienceCountsPeopleNotCodes(t *testing.T) {
	s := facesStore(t)
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	s.AudienceEdges, s.AudienceKeepDays = true, 60
	s.CommentShare = 1 // all stored, so the AI's readings can be written
	ctx := context.Background()
	now := time.Now()
	n := now.In(s.Loc)
	at := time.Date(n.Year(), n.Month(), n.Day(), 12, 0, 0, 0, s.Loc).AddDate(0, 0, -1) // yesterday, in the window
	const page = "fb:account:7"
	handle := handleID(contracts.FacebookHandleSHA256("someone"))
	var items []*core.Item
	add := func(it *core.Item, obs []location.Observation) *core.Item {
		it.AuthorNameRead, it.AuthorLocation = true, obs
		items = append(items, it)
		return it
	}
	// One person under three codes, two codes without a handle, five
	// numbers.
	coded := add(codeItem("a1", "pfbidA1", "Some.One", "نص", at), iqName)
	add(codeItem("a2", "pfbidA2", "some.one", "نص", at), iqName)
	add(codeItem("a3", "pfbidA3", "some.one", "نص", at), iqName)
	none := add(codeItem("b1", "pfbidB1", "", "نص", at), iqName)
	add(codeItem("b2", "pfbidB2", "", "نص", at), iqName)
	for i := range 5 {
		it := erItem(fmt.Sprintf("fb:comment:n%d", i), core.KindComment, page, fmt.Sprintf("fb:account:10%d", i), at)
		it.Platform = "facebook"
		add(it, iqName)
	}
	if _, err := s.Ingest(ctx, items, plan); err != nil {
		t.Fatal(err)
	}
	day := at.In(s.Loc).Format(time.DateOnly)
	if got := audienceRows(t, s); got[page+">"+handle+"@"+day] != 3 || got[page+">fb:account:pfbidB1@"+day] != 1 || len(got) != 8 {
		t.Fatalf("rows %v", got)
	}
	write(t, s, coded, core.Result{Lang: "ar", Dialect: "iraqi"})
	write(t, s, none, core.Result{Lang: "ar", Dialect: "iraqi"})

	// A place of a code, decided and sent before this counting began, and
	// changed since.
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.account_locations (account_id, platform, basis, country, confidence, signals, computed_at)
		VALUES ('fb:account:pfbidB1', 'fb', 1, 'IQ', 0.9, '[]', now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.location_published (account_id, version, hash) VALUES ('fb:account:pfbidB1', 3, '\x01')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.location_publish_queue (account_id) VALUES ('fb:account:pfbidB1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DecideLocations(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.location_inputs WHERE account_id LIKE 'fb:account:pfbid%'`); n != 0 {
		t.Fatalf("%d codes have a place kept", n)
	}
	st, err := s.PublishLocations(ctx, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	if st.Records != 5 || st.Tombstones != 0 || st.Skipped != 2 {
		t.Fatalf("places sent %+v; want the five numbers', and nothing for a handle or a code", st)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.location_published WHERE account_id = 'fb:account:pfbidB1' AND version = 3 AND hash = '\x01'`); n != 1 {
		t.Fatal("the record sent for a code before didn't stay as it was")
	}

	_, got := runAudienceMix(t, s, now)
	m := got[page].msg
	if m == nil || m.Comments != 10 || m.Commenters != 6 || m.CommentersLocated != 6 || shares(m.Countries)["IQ"] != 6 || m.CommentersWithLanguage != 1 {
		t.Fatalf("mix %v; want 10 comments by 6 people, all in Iraq, one with a language", m)
	}

	if _, err := s.ErasePersonal(ctx, core.PersonalErasure{RequestID: "r1", Subject: "account", SubjectID: "fb:account:pfbidA2", Platform: "facebook",
		ReplacementID: "fb:account:erased:r1", OrderRef: "D-098/r1", RequestedAt: at}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyErasureRequest(ctx, "r1", "analysis"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SELECT count(*) FROM analysis.account_numbers WHERE account_id = '` + handle + `'`,
		`SELECT count(*) FROM analysis.location_inputs WHERE account_id = '` + handle + `'`,
		`SELECT count(*) FROM analysis.account_locations WHERE account_id = '` + handle + `'`,
	} {
		if n := count(t, s, q); n != 0 {
			t.Errorf("%d rows left after the erasure: %s", n, q)
		}
	}
	if got := audienceRows(t, s); len(got) != 7 {
		t.Errorf("rows after the erasure %v", got)
	}
}
