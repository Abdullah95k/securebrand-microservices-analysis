package app

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestKeptWaiting: old comments stay on the list, and are queued as they come,
// on every page a client has or watches, though the portal's sets don't count
// yet, and when they name a brand, one of its keywords, or any name of the
// portal's list. Before that list has come nothing is said. No name or page is
// logged.
func TestKeptWaiting(t *testing.T) {
	ctx := context.Background()
	db := testenv.Postgres(t)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Analysis.Comments.OldWaiting.Check, cfg.Analysis.Comments.OldWaiting.SetAside = true, true
	cfg.Analysis.Urgent.HotAccounts = []string{"fb:page:11"}
	tax, err := taxonomy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(db, time.UTC)
	a := &App{Cfg: cfg, Store: st, Pipeline: pipeline.New(st, nil, tax, cfg.Analysis, nil)}
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	for _, q := range []string{
		`INSERT INTO analysis.clients (client_id, name) VALUES ('c', 'c')`,
		`INSERT INTO analysis.portal_clients (client_id, event_id, sent_at) VALUES ('org', 'e', now())`,
		`INSERT INTO analysis.portal_sources (client_id, account_id, role) VALUES ('org', 'fb:account:22', 'own'), ('org', 'tt:account:33', 'watched')`,
		`INSERT INTO analysis.full_read_set (key, kind, source_id) VALUES ('fb:post:44', 'post', 'fb:page:1')`,
		`INSERT INTO analysis.entities (entity_id, name, type) VALUES ('zain-iraq', 'زين العراق', 'brand'), ('other', 'شركة اخرى', 'brand')`,
		`INSERT INTO analysis.client_entities (client_id, entity_id, role) VALUES ('c', 'zain-iraq', 'own')`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if kept, err := a.keptWaiting(ctx); err != nil || kept != nil {
		t.Fatalf("without the portal's names: %v, %v; want nothing said", kept != nil, err)
	}
	if a.Pipeline.HoldsOld(&core.Item{SourceID: "fb:page:1", ThreadID: "fb:post:1", Text: "السلام"}) {
		t.Fatal("held as it comes, before the portal's names are here")
	}
	if _, err := st.StoreNameSet(ctx, store.NameSet{EventID: "e1", SentAt: time.Now(), Names: []string{"مطعم الورد"}}); err != nil {
		t.Fatal(err)
	}
	kept, err := a.keptWaiting(ctx)
	if err != nil || kept == nil {
		t.Fatalf("%v, %v", kept != nil, err)
	}
	for what, x := range map[string]struct {
		it          core.Item
		page, named bool
	}{
		"any other":                     {core.Item{SourceID: "fb:page:1", ThreadID: "fb:post:1", Text: "السلام عليكم"}, false, false},
		"on a hot page":                 {core.Item{SourceID: "fb:page:11", ThreadID: "fb:post:1", Text: "السلام"}, true, false},
		"on it, in its other form":      {core.Item{SourceID: "fb:account:11", ThreadID: "fb:post:1", Text: "السلام"}, true, false},
		"on a portal page, other form":  {core.Item{SourceID: "fb:page:22", ThreadID: "fb:post:1", Text: "السلام"}, true, false},
		"on a watched page":             {core.Item{SourceID: "tt:account:33", ThreadID: "tt:post:1", Text: "السلام"}, true, false},
		"under a post read in full":     {core.Item{SourceID: "fb:page:1", ThreadID: "fb:post:44", Text: "السلام"}, true, false},
		"naming a client's brand":       {core.Item{SourceID: "fb:page:1", ThreadID: "fb:post:1", Text: "خدمة زين العراق ضعيفة"}, false, true},
		"naming one nobody follows":     {core.Item{SourceID: "fb:page:1", ThreadID: "fb:post:1", Text: "خدمة شركة اخرى ضعيفة"}, false, false},
		"naming a name of the portal's": {core.Item{SourceID: "fb:page:1", ThreadID: "fb:post:1", Text: "جربت مطعم الورد امس"}, false, true},
	} {
		page, named := kept(&x.it)
		if page != x.page || named != x.named {
			t.Errorf("%s: page %v, named %v; want %v, %v", what, page, named, x.page, x.named)
		}
		if got := a.Pipeline.HoldsOld(&x.it); got == (x.page || x.named) {
			t.Errorf("%s: held as it comes: %v", what, got)
		}
		if got := a.Pipeline.OldStays(&x.it); got != (x.page || x.named) {
			t.Errorf("%s: read as a top one: %v", what, got)
		}
	}
	for reason, want := range map[string][2]bool{core.ReadHot: {true, false}, core.ReadBrand: {false, true}, core.ReadTop: {}, core.ReadSample: {}} {
		if page, named := kept(&core.Item{SourceID: "fb:page:1", ThreadID: "fb:post:1", Text: "نص", ReadReason: reason}); page != want[0] || named != want[1] {
			t.Errorf("to be read as %s: page %v, named %v", reason, page, named)
		}
	}
	for _, secret := range []string{"الورد", "زين", "account:22", "account:33"} {
		if strings.Contains(log.String(), secret) {
			t.Fatalf("the log holds a name or a page: %s", log.String())
		}
	}
}
