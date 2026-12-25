package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/bots"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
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
		if err := queueHold(b, it); err != nil {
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
	want := []string{"fb:handle:some.one", "fb:handle:some.one", "", "fb:account:42", "fb:handle:some.one", ""}
	var have []string
	for _, text := range []string{"نص اول", "نص ثاني", "نص ثالث", "نص رابع", "نص خامس", "نص سادس"} {
		have = append(have, got[text])
	}
	if len(got) != 6 || !slices.Equal(have, want) {
		t.Fatalf("authors %q, want %q", have, want)
	}
}
