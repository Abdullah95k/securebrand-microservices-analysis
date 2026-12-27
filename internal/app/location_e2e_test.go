package app_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestAccountLocationEndToEnd runs ingest (with analysis.location.enabled)
// and relay against real Postgres and Redpanda: a fake platform publishes a
// page's own record, stating where it is, and a comment by a person whose
// display name carries a flag. Both come out on
// analysis.account_location.v1 keyed by the account (every record, the
// owner's choice), passing the contract's conformance checks.
func TestAccountLocationEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	e := newE2E(t, ctx, []string{"content"})
	e.cfg.Analysis.Location.Enabled = true
	e.cfg.Analysis.Location.Every = 200 * time.Millisecond
	// The comment network too (D-101 L5a), its roll-up and sizes.
	e.cfg.Analysis.Audience.Enabled = true
	e.cfg.Analysis.Audience.Every = 200 * time.Millisecond
	e.app.Store.AudienceEdges, e.app.Store.AudienceKeepDays = true, e.cfg.Analysis.Audience.KeepDays // set by app.New
	// And the daily audience mix (L5b), due at once.
	e.cfg.Analysis.Audience.Mix.Enabled = true
	e.cfg.Analysis.Audience.Mix.After = 0
	e.cfg.Analysis.Audience.Mix.Every = 200 * time.Millisecond
	pf := fakePlatform{t: t, prod: e.prod}

	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	v := now.UnixMicro()
	const page, person = "fb:account:42", "fb:account:501"
	pf.send(ctx, topics.ContentAccount, page, &contentv1.Account{
		Envelope: envelope("account", page, "42", now, v), Type: contentv1.AccountType_ACCOUNT_TYPE_PAGE,
		Handle: "agent.page", DisplayName: "Agent Page", StatedCountryCode: "IQ",
		Location: &contentv1.Location{Name: "Basra", CountryCode: "IQ", City: "Basra"}})
	text := func(s string) *contentv1.Text { return &contentv1.Text{Text: s, PlatformLanguage: "ar"} }
	visible := &contentv1.Status{Availability: contentv1.Availability_AVAILABILITY_VISIBLE}
	pf.send(ctx, topics.ContentPost, "fb:post:7", &contentv1.Post{Envelope: envelope("post", "fb:post:7", "7", now, v),
		AccountId: page, Account: &contentv1.AccountRef{Id: page, Handle: "agent.page", DisplayName: "Agent Page"},
		Text: text("عرض جديد"), PublishedAt: published(now), Status: visible})
	pf.send(ctx, topics.ContentComment, "fb:post:7", &contentv1.Comment{Envelope: envelope("comment", "fb:comment:70", "70", now, v),
		PostId: "fb:post:7", AccountId: page, Author: &contentv1.Author{Account: &contentv1.AccountRef{Id: person, DisplayName: "حيدر 🇮🇶"}},
		Text: text("حلو"), PublishedAt: published(now), Status: visible})
	// Yesterday's comment by the same person: in the mix's window. The first
	// one isn't, unless it is from yesterday too (until 01:00 Iraq time).
	pf.send(ctx, topics.ContentComment, "fb:post:7", &contentv1.Comment{Envelope: envelope("comment", "fb:comment:71", "71", now, v),
		PostId: "fb:post:7", AccountId: page, Author: &contentv1.Author{Account: &contentv1.AccountRef{Id: person, DisplayName: "حيدر 🇮🇶"}},
		Text: text("حلو كلش"), PublishedAt: published(now.Add(-26 * time.Hour)), Status: visible})

	stop := e.run(t, ctx, "ingest", "relay")
	defer stop()

	got := consume(t, ctx, e.brokers, e.cfg.Kafka.TopicPrefix+topics.AnalysisAccountLocation, 2)
	locs := map[string]*analysisv1.AccountLocation{}
	for key, r := range got {
		var m analysisv1.AccountLocation
		if err := proto.Unmarshal(r.Value, &m); err != nil {
			t.Fatal(err)
		}
		if err := conformance.AccountLocation(&m, conformance.Options{Production: true}); err != nil {
			t.Fatalf("%s: conformance: %v", key, err)
		}
		for _, h := range r.Headers {
			if h.Key == "sb-type" && string(h.Value) != string(proto.MessageName(&m)) {
				t.Errorf("%s: sb-type %q", key, h.Value)
			}
		}
		locs[key] = &m
	}
	if m := locs[page]; m.GetBasis() != analysisv1.LocationBasis_LOCATION_BASIS_STATED || m.GetCountryCode() != "IQ" ||
		m.GetSubdivisionCode() != "IQ-BA" || m.GetCity() != "Basra" || m.GetPlatform() != "fb" {
		t.Errorf("page: %v", m)
	}
	if m := locs[person]; m.GetCountryCode() != "IQ" || m.GetCity() != "" || len(m.GetSignals()) != 1 ||
		m.GetSignals()[0].GetKind() != analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_NAME {
		t.Errorf("person: %v", m)
	}
	// The comment's row in the network: the page and its commenter.
	if n := count(t, e.app, `SELECT count(*) FROM analysis.audience_comments c JOIN analysis.account_numbers o ON o.num = c.owner
		JOIN analysis.account_numbers p ON p.num = c.commenter WHERE o.account_id = '`+page+`' AND p.account_id = '`+person+`'`); n != 2 {
		t.Errorf("%d rows in the comment network for the comments, want 2", n)
	}
	waitFor(t, ctx, func() bool { return testutil.ToFloat64(ametrics.AudienceBytes) > 0 })

	// The audience mix: run again now that the comments and the person's
	// location are in (the first run may have come before them), then
	// read the page's latest record.
	if _, err := e.app.DB.Exec(ctx, `DELETE FROM analysis.audience_mix_runs`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ctx, func() bool {
		return count(t, e.app, `SELECT count(*) FROM analysis.audience_mix_runs WHERE finished_at IS NOT NULL`) == 1
	})
	version := count(t, e.app, `SELECT coalesce(max(version), 0) FROM analysis.audience_mix_published WHERE account_id = '`+page+`' AND hash IS NOT NULL`)
	if version == 0 {
		t.Fatal("no audience mix sent for the page")
	}
	mix := latestMix(t, ctx, e.brokers, e.cfg.Kafka.TopicPrefix+topics.AnalysisAudienceMix, fmt.Sprintf("%s:%d", page, version))
	if err := conformance.AudienceMix(mix, conformance.Options{Production: true}); err != nil {
		t.Fatalf("audience mix: conformance: %v", err)
	}
	iraq := time.FixedZone("Asia/Baghdad", 3*3600)
	y, m, d := mix.GetComputedAt().AsTime().In(iraq).Date()
	today, comments := time.Date(y, m, d, 0, 0, 0, 0, iraq), int64(1)
	if now.Before(today) {
		comments = 2
	}
	if !mix.GetWindowEnd().AsTime().Equal(today) {
		t.Errorf("the window ends %s, not %s", mix.GetWindowEnd().AsTime().In(iraq), today)
	}
	if mix.GetAccountId() != page || mix.GetComments() != comments || mix.GetCommenters() != 1 || mix.GetCommentersLocated() != 1 ||
		len(mix.GetCountries()) != 1 || mix.GetCountries()[0].GetValue() != "other" || mix.GetWindowDays() != 30 {
		t.Errorf("audience mix %v", mix)
	}
	waitFor(t, ctx, func() bool { return testutil.ToFloat64(ametrics.AudienceMixWindow) > 0 })
}

// latestMix reads the topic from the start until the record with eventID.
func latestMix(t *testing.T, ctx context.Context, brokers []string, topic, eventID string) *analysisv1.AudienceMix {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ConsumeTopics(topic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	for ctx.Err() == nil {
		var found *analysisv1.AudienceMix
		cl.PollFetches(ctx).EachRecord(func(r *kgo.Record) {
			var m analysisv1.AudienceMix
			if r.Value != nil && proto.Unmarshal(r.Value, &m) == nil && m.GetEventId() == eventID {
				found = &m
			}
		})
		if found != nil {
			return found
		}
	}
	t.Fatalf("no %s on %s", eventID, topic)
	return nil
}
