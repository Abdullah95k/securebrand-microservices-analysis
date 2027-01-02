package pipeline_test

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// brandTerms: a keyword tied to a tracked entity by its group, one tied by
// its spelling, one naming an untracked entity, and one naming none.
var brandTerms = []store.KeywordTerm{
	{KeywordID: "zain-iraq:ar:زين", Spelling: "زين"},
	{KeywordID: "zain-iraq:ar:زين", Spelling: "zaiin", VariantID: "v1"},
	{KeywordID: "zain-iraq:ar:زين", Spelling: "خط", VariantID: "v2", Ambiguous: true},
	{KeywordID: "k-1a2b:ar:زين العراق", Spelling: "زين العراق"},
	{KeywordID: "k-1a2b:ar:زين العراق", Spelling: "zain-iq", VariantID: "v3"},
	{KeywordID: "k-9f8e:ar:كورك", Spelling: "كورك"},
	{KeywordID: "k-9f8e:ar:كورك", Spelling: "korekk", VariantID: "v4"},
	{KeywordID: "baghdad:ar:بغداد", Spelling: "بغداد"},
	{KeywordID: "baghdad:ar:بغداد", Spelling: "bagdad", VariantID: "v5"},
}

func brandRegistry() *entities.Registry {
	return entities.New([]entities.Entity{
		{ID: "zain-iraq", Name: "Zain Iraq", NameAR: "زين العراق", Type: "brand", Tracked: true},
		{ID: "korek", Name: "Korek Telecom", NameAR: "كورك", Type: "brand"},
	}, nil, nil)
}

// TestPlanReadReasons (owner D-093): a post is read as a post; a comment
// naming a tracked entity, or a keyword tied to one (by group or
// spelling) or its variant, as brand; one on a hot-tier account's post as
// hot (brand first). An ambiguous variant, an untracked entity's keyword
// and an unrelated keyword give no reason.
func TestPlanReadReasons(t *testing.T) {
	e := setup(t, func(c *config.Analysis) {
		c.Urgent.HotAccounts = []string{"fb:page:hot"}
		c.Urgent.TrackedEntities = true
		c.Comments.AlwaysBrand = true
	})
	e.p.SetEntities(brandRegistry())
	if n := e.p.SetBrandKeywords(brandTerms); n != 2 {
		t.Fatalf("%d keywords tied to a brand, want 2", n)
	}
	at := time.Now().UTC()
	item := func(kind, source, text string) *core.Item {
		return &core.Item{ContentID: "fb:x:1", Platform: "facebook", Kind: kind, SourceID: source, ThreadID: "fb:post:1",
			CreatedAt: at, ObservedAt: at, Text: text, Status: core.StatusVisible}
	}
	for _, tc := range []struct {
		name     string
		it       *core.Item
		read     string
		priority int
	}{
		{"post", item(core.KindPost, "fb:page:1", "منشور عادي"), core.ReadPost, core.PriorityNormal},
		{"tracked alias", item(core.KindComment, "fb:page:1", "شبكة زين العراق ممتازة"), core.ReadBrand, core.PriorityUrgent},
		{"variant of a keyword tied by group", item(core.KindComment, "fb:page:1", "اكو zaiin هنا"), core.ReadBrand, core.PriorityNormal},
		{"variant of a keyword tied by spelling", item(core.KindComment, "fb:page:1", "zain-iq best"), core.ReadBrand, core.PriorityNormal},
		{"ambiguous variant", item(core.KindComment, "fb:page:1", "خط"), "", core.PriorityNormal},
		{"untracked entity's keyword", item(core.KindComment, "fb:page:1", "korekk"), "", core.PriorityNormal},
		{"unrelated keyword", item(core.KindComment, "fb:page:1", "bagdad"), "", core.PriorityNormal},
		{"hot account", item(core.KindReply, "fb:page:hot", "رد عادي"), core.ReadHot, core.PriorityUrgent},
		{"hot account and brand", item(core.KindComment, "fb:page:hot", "zaiin"), core.ReadBrand, core.PriorityUrgent},
	} {
		if p := e.p.Plan(tc.it); p.Read != tc.read || p.Priority != tc.priority {
			t.Errorf("%s: read %q at priority %d, want %q at %d", tc.name, p.Read, p.Priority, tc.read, tc.priority)
		}
	}

	// always_brand off: only a tracked alias that takes the real-time lane
	// keeps the brand reason.
	off := setup(t, func(c *config.Analysis) {
		c.Urgent.TrackedEntities = true
		c.Comments.AlwaysBrand = false
	})
	off.p.SetEntities(brandRegistry())
	off.p.SetBrandKeywords(brandTerms)
	if p := off.p.Plan(item(core.KindComment, "fb:page:1", "zaiin")); p.Read != "" {
		t.Errorf("always_brand off: a keyword variant read as %q", p.Read)
	}
	if p := off.p.Plan(item(core.KindComment, "fb:page:1", "زين العراق")); p.Read != core.ReadBrand {
		t.Errorf("always_brand off: a tracked alias read as %q", p.Read)
	}
}

// A post that names what a client follows doesn't wait for its pictures and
// videos, while others do.
func TestBrandPostsDontWait(t *testing.T) {
	ctx := context.Background()
	for _, wait := range []time.Duration{0, 4 * time.Hour} {
		e := setup(t, func(c *config.Analysis) {
			c.Urgent.TrackedEntities, c.Comments.AlwaysBrand = false, true
			c.MediaContext.Posts, c.MediaContext.Wait = true, wait
		})
		e.p.SetEntities(brandRegistry())
		e.p.SetBrandKeywords(brandTerms)
		if _, err := e.s.StoreNameSet(ctx, store.NameSet{EventID: "e1", SentAt: time.Now(), Names: []string{"asiacell", "held"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.JudgeNames(ctx, time.Now(), []store.NameChoice{{EventID: "e1", Place: 0}}, nil); err != nil {
			t.Fatal(err)
		}
		f, err := e.s.LoadNames(ctx)
		if err != nil {
			t.Fatal(err)
		}
		e.p.SetNames(f)
		for text, brand := range map[string]bool{"شبكة زين العراق ممتازة": true, "اكو zaiin هنا": true, "Asiacell offers": true,
			"منشور عادي": false, "korekk": false, "held back": false, "": false} {
			it := post()
			it.Text = text
			p := e.p.Plan(it)
			if p.NoWait != (brand && wait > 0) || p.Looked || p.Names != nil || p.Read != core.ReadPost {
				t.Errorf("waiting %v, %q: %+v", wait, text, p)
			}
		}
		it := post()
		it.Kind, it.Text = core.KindComment, "zaiin"
		if p := e.p.Plan(it); p.NoWait {
			t.Error("a comment was asked about, though comments never wait")
		}
	}
}

// TestPlanTrackedNames (owner D-112): once a set is held, a comment is
// looked through for its names and counted by them; it is read as before.
// A post isn't looked through, nor anything without a set.
func TestPlanTrackedNames(t *testing.T) {
	e := setup(t, nil)
	ctx := context.Background()
	item := func(kind, text string) *core.Item {
		return &core.Item{ContentID: "fb:x:1", Platform: "facebook", Kind: kind, SourceID: "fb:page:1", ThreadID: "fb:post:1",
			Text: text, Status: core.StatusVisible}
	}
	if p := e.p.Plan(item(core.KindComment, "korek")); p.Looked || p.Names != nil {
		t.Fatalf("no set: %+v", p)
	}
	if _, err := e.s.StoreNameSet(ctx, store.NameSet{EventID: "e1", SentAt: time.Now(), Names: []string{"korek", "zain"}}); err != nil {
		t.Fatal(err)
	}
	f, err := e.s.LoadNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e.p.SetNames(f)
	if p := e.p.Plan(item(core.KindReply, "Zain or KOREK?")); !p.Looked || len(p.Names) != 2 || p.ReadNames != nil || p.Read != "" ||
		p.Priority != core.PriorityNormal {
		t.Errorf("two names, not judged yet: %+v", p)
	}
	if _, err := e.s.JudgeNames(ctx, time.Now(), []store.NameChoice{{EventID: "e1", Place: 0}}, nil); err != nil {
		t.Fatal(err)
	}
	if f, err = e.s.LoadNames(ctx); err != nil {
		t.Fatal(err)
	}
	e.p.SetNames(f)
	// Whether it is read for it is Ingest's to say: the day has a limit.
	if p := e.p.Plan(item(core.KindReply, "Zain or KOREK?")); len(p.Names) != 2 || len(p.ReadNames) != 1 || p.ReadNames[0] != p.Names[0] || p.Read != "" {
		t.Errorf("one of them released: %+v", p)
	}
	if p := e.p.Plan(item(core.KindComment, "hello")); !p.Looked || p.Names != nil {
		t.Errorf("no name: %+v", p)
	}
	if p := e.p.Plan(item(core.KindPost, "korek")); p.Looked || p.Names != nil {
		t.Errorf("a post: %+v", p)
	}
}

// TestBudgetSampleReserve: while the comment sample is below 1, it may use
// only analysis.comments.sample_budget_share of the day's cap, and of each
// route's cap; at 1 there is no reserve.
func TestBudgetSampleReserve(t *testing.T) {
	ctx := context.Background()
	e := setup(t, func(c *config.Analysis) {
		c.Budget.DailyUSD = 60
		c.Comments.SampleShare = 0.1
		c.Comments.SampleBudgetShare = 0.8
	})
	if r, err := e.p.Budget.Reserved(ctx, core.RouteComment); err != nil || r {
		t.Fatalf("nothing spent: reserved %v (%v)", r, err)
	}
	e.p.Budget.Add(core.RouteComment, 47.9)
	if r, _ := e.p.Budget.Reserved(ctx, core.RouteComment); r {
		t.Fatal("reserved under 80% of the cap")
	}
	e.p.Budget.Add(core.RouteComment, 0.2)
	if r, _ := e.p.Budget.Reserved(ctx, core.RouteComment); !r {
		t.Fatal("not reserved at 80% of the cap")
	}
	if r, _ := e.p.Budget.Reserved(ctx, core.RoutePost); !r {
		t.Fatal("the day's reserve not kept on every route")
	}

	// The comment route's own cap ($40) runs out before the day's: its
	// reserve starts at $32, and the post route's isn't touched.
	route := setup(t, func(c *config.Analysis) {
		c.Budget.DailyUSD = 60
		c.Comments.SampleShare = 0.1
		c.Comments.SampleBudgetShare = 0.8
		rc := c.Routes[core.RouteComment]
		rc.DailyUSD = 40
		c.Routes[core.RouteComment] = rc
	})
	if r, err := route.p.Budget.Reserved(ctx, core.RouteComment); err != nil || r {
		t.Fatalf("nothing spent on the route: reserved %v (%v)", r, err)
	}
	route.p.Budget.Add(core.RouteComment, 31.9)
	if r, _ := route.p.Budget.Reserved(ctx, core.RouteComment); r {
		t.Fatal("reserved under 80% of the route's cap")
	}
	route.p.Budget.Add(core.RouteComment, 0.2)
	if r, _ := route.p.Budget.Reserved(ctx, core.RouteComment); !r {
		t.Fatal("not reserved at 80% of the route's cap")
	}
	if r, _ := route.p.Budget.Reserved(ctx, core.RoutePost); r {
		t.Fatal("the comment route's reserve held the post route back")
	}

	all := setup(t, func(c *config.Analysis) {
		c.Budget.DailyUSD = 60
		c.Comments.SampleShare = 1
	})
	all.p.Budget.Add(core.RouteComment, 59)
	if r, _ := all.p.Budget.Reserved(ctx, core.RouteComment); r {
		t.Fatal("reserved with every comment read")
	}
}
