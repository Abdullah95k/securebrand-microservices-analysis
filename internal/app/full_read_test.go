package app

import (
	"bytes"
	"context"
	"fmt"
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

// TestFullReadJob: the job finds a new account's older comments at once; with
// money it queues them, and once the money is off it gives them their usual
// place back. Its log holds counts alone.
func TestFullReadJob(t *testing.T) {
	ctx := context.Background()
	db := testenv.Postgres(t)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Analysis.Comments.Full.Enabled = true
	st := store.New(db, time.UTC)
	st.CommentShare, st.CommentTop, st.ShortHolds, st.NewestFirst = 0.10, 3, true, true
	tax, err := taxonomy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	a := &App{Cfg: cfg, Store: st, Pipeline: pipeline.New(st, nil, tax, cfg.Analysis, nil)}
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)

	const page = "fb:account:777123"
	now := time.Now().UTC()
	var items []*core.Item
	for i := range 40 {
		post := fmt.Sprintf("fb:post:%d", i%2)
		items = append(items, &core.Item{ContentID: fmt.Sprintf("fb:comment:%d", i), Platform: "facebook", Kind: core.KindComment, SourceID: page,
			ThreadID: post, ParentID: post, AuthorKey: []byte{byte(i)}, CreatedAt: now.AddDate(0, 0, -6), ObservedAt: now, Text: "نص", Status: core.StatusVisible, Version: 1})
	}
	if _, err := st.Ingest(ctx, items, a.Pipeline.Plan); err != nil {
		t.Fatal(err)
	}
	job := a.fullRead()
	run := func(aside, queued int64) {
		t.Helper()
		if err := job(ctx); err != nil {
			t.Fatal(err)
		}
		if l, q, err := st.FullWaiting(ctx); err != nil || l != aside || q != queued {
			t.Fatalf("%d aside and %d queued (%v), want %d and %d", l, q, err, aside, queued)
		}
	}
	run(0, 0)
	if _, err := st.SetFull(ctx, []store.FullKey{{Kind: store.FullAccount, Key: page}}, false); err != nil {
		t.Fatal(err)
	}
	drawn := int64(0) // those of the sample are in the queue already
	for _, it := range items {
		if core.InSample(it.ContentID, 0.10) {
			drawn++
		}
	}
	if drawn == 0 {
		t.Fatal("none of the test's comments is in the sample")
	}
	run(40-drawn, 0)
	a.Pipeline.Budget.Full = config.HistoryLine{DailyUSD: 1, TotalUSD: 5}
	run(0, 40)
	a.Pipeline.Budget.Full = config.HistoryLine{}
	run(0, 0)
	// A page that left: what waits for it goes off the list.
	if _, err := db.Exec(ctx, `INSERT INTO analysis.full_read_waiting (content_id, source_id, post_id, created_at) VALUES ('fb:comment:x', $1, 'fb:post:1', now())`, page); err != nil {
		t.Fatal(err)
	}
	run(1, 0)
	if _, err := db.Exec(ctx, `DELETE FROM analysis.full_read_set`); err != nil {
		t.Fatal(err)
	}
	run(0, 0)
	if out := log.String(); !strings.Contains(out, "found_set_aside=") || strings.Contains(out, "777123") || strings.Contains(out, "fb:") {
		t.Fatalf("the log:\n%s", out)
	}
}

// TestFullResendJob: with resend on the job sends a drawn comment of the set,
// whose post has nothing waiting, once more as hot; without, it leaves it.
func TestFullResendJob(t *testing.T) {
	ctx := context.Background()
	db := testenv.Postgres(t)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Analysis.Comments.Full.Enabled = true
	st := store.New(db, time.UTC)
	st.CommentShare, st.CommentTop, st.ShortHolds = 0.10, 3, true
	tax, err := taxonomy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	a := &App{Cfg: cfg, Store: st, Pipeline: pipeline.New(st, nil, tax, cfg.Analysis, nil)}
	id := ""
	for i := 0; id == "" || !core.InSample(id, 0.10); i++ {
		id = fmt.Sprintf("fb:comment:%d", i)
	}
	now := time.Now().UTC().Truncate(time.Second)
	it := &core.Item{ContentID: id, Platform: "facebook", Kind: core.KindComment, SourceID: "fb:account:1", ThreadID: "fb:post:1", ParentID: "fb:post:1",
		AuthorKey: []byte{1}, CreatedAt: now.AddDate(0, 0, -6), ObservedAt: now, Text: "نص", Status: core.StatusVisible, Version: 1}
	if _, err := st.Ingest(ctx, []*core.Item{it}, a.Pipeline.Plan); err != nil {
		t.Fatal(err)
	}
	read := *it
	read.ReadReason = core.ReadSample
	if _, err := st.WriteResults(ctx, []store.ItemResult{{Item: read, Route: core.RouteComment, InputHash: it.InputHash(), Result: core.Result{Lang: "ar", Sentiment: "neutral"},
		Prov: core.Provenance{Model: "m", AnalyzedAt: now}}}, store.RequestOutcome{}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetFull(ctx, []store.FullKey{{Kind: store.FullAccount, Key: "fb:account:1"}}, false); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		resend bool
		want   string
	}{{false, core.ReadSample}, {true, core.ReadHot}} {
		cfg.Analysis.Comments.Full.Resend = x.resend
		if err := a.fullRead()(ctx); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := db.QueryRow(ctx, `SELECT read_reason FROM analysis.content_items WHERE content_id = $1`, id).Scan(&got); err != nil || got != x.want {
			t.Fatalf("resend %v: read as %s, want %s (%v)", x.resend, got, x.want, err)
		}
	}
}
