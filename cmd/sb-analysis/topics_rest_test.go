package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestTopicsRest: the report counts for several limits, marks the one in use,
// names no topic and changes nothing.
func TestTopicsRest(t *testing.T) {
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
	version, err := st.ImportTaxonomy(ctx, tax, "seed")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO analysis.topics (topic_id, parent_id, name_en, status, source, ord, approved_at, updated_at)
			VALUES ('economy.camels', 'economy', 'Camels', 'active', 'model', 999, now() - interval '30 days', now() - interval '30 days')`,
		`INSERT INTO analysis.provider_requests (request_id, route, lane, provider, model, items, status) VALUES (gen_random_uuid(), 'comment', 'batch', 'p', 'm', 99997, 'done')`,
		`INSERT INTO analysis.media_analyses (media_id, platform, kind, analyzed_at, provider, model, prompt_version, taxonomy_version, result)
			SELECT 'm' || n, 'facebook', 'image', now(), 'p', 'm', 'p1', 't1', '{"topics": ["economy.camels"]}' FROM generate_series(1, 3) n`,
		// Asked for no topic (media.perceive_only).
		`INSERT INTO analysis.media_analyses (media_id, platform, kind, analyzed_at, provider, model, prompt_version, taxonomy_version, result)
			SELECT 'seen' || n, 'facebook', 'image', now(), 'p', 'm', 'p5+see', '', '{"sentiment": ""}' FROM generate_series(1, 500) n`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	var b bytes.Buffer
	if err := topicsRest(ctx, st, config.TopicsRest{After: 21 * 24 * time.Hour, MinShare: 0.0001}, &b); err != nil {
		t.Fatal(err)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{"1 of those on it may rest: on it for 21 days", "read in that time: 100000 texts", "50000 2 0 0", "20000 5 1 3", "10000 10 1 3 <- min_share", "(now: off)"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	if strings.Contains(strings.ToLower(out), "camel") {
		t.Errorf("a topic is named in:\n%s", b.String())
	}
	if l, err := st.LoadTaxonomy(ctx); err != nil || l.Version != version || !l.Valid("economy.camels") {
		t.Errorf("the report changed the list: %v", err)
	}
}
