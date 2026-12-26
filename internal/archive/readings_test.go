package archive

import (
	"context"
	"encoding/hex"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// allowance counts, and limits each read to its estimate.
type allowance struct{ est, used, reads uint64 }

func (a *allowance) Reserve(_ context.Context, est uint64) (uint64, error) {
	a.est, a.reads = a.est+est, a.reads+1
	return max(est, 1), nil
}
func (a *allowance) Spend(rows uint64) { a.used += rows }

// TestReadings: every reading of the window once, all fields as they were
// published, in steps that read little more than they give.
func TestReadings(t *testing.T) {
	admin, db := testDB(t)
	ctx := context.Background()
	november := Window{From: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), Until: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	hash := strings.Repeat("ab", 32)
	columns := `(event_id, platform, id, observed_at, version, purpose, input_hash, prompt_version, sentiment_label)`
	// 300,000 readings in three parts, one item in 10 read twice, one step of
	// a third platform; October and December aren't asked for.
	admin(`INSERT INTO %[1]s.item_analysis ` + columns + ` SELECT concat('e', toString(number)), ['facebook', 'tiktok'][1 + number % 2],
		concat('x:comment:', toString(cityHash64(number))), toDateTime64('2026-11-05 00:00:00', 6, 'UTC') + number, 1, '', '` + hash + `', 'p5', 'neutral' FROM numbers(200000)`)
	admin(`INSERT INTO %[1]s.item_analysis ` + columns + ` SELECT concat('e', toString(number)), ['facebook', 'tiktok'][1 + number % 2],
		concat('x:comment:', toString(cityHash64(number))), toDateTime64('2026-11-05 00:00:00', 6, 'UTC') + number, 1, '', '` + hash + `', 'p5', 'neutral' FROM numbers(200000, 70000)`)
	admin(`INSERT INTO %[1]s.item_analysis ` + columns + ` SELECT concat('f', toString(number)), ['facebook', 'tiktok'][1 + number % 2],
		concat('x:comment:', toString(cityHash64(number))), toDateTime64('2026-11-20 00:00:00', 6, 'UTC'), 2, '', '` + hash + `', 'p5', 'negative' FROM numbers(300000) WHERE number % 10 = 1`)
	for _, day := range []string{"2026-10-31 23:59:59", "2026-12-01 00:00:00"} {
		admin(`INSERT INTO %[1]s.item_analysis `+columns+` VALUES ('o', 'facebook', 'x:comment:0', ?, 9, '', '', '', '')`, day)
	}
	admin(`INSERT INTO %[1]s.item_analysis (event_id, platform, id, observed_at, version, purpose, input_hash, route, lane, provider, model, prompt_version,
		taxonomy_version, schema_version, fallback, analyzed_at, lang, dialect, script, code_switch, sentiment_label, sentiment_score, sentiment_confidence,
		sentiment_calibrated_confidence, entities, topics, keywords, intent, emotion, toxicity_level, toxicity_hate, toxicity_threat, spam, sarcasm, urgent,
		private_person_mentions, refused, ad_type, legal, entity_ids, matched_entity_ids) VALUES
		('y1', 'youtube', 'yt:post:1', '2026-11-09 10:00:00', 3, '', '` + hash + `', 'post', 'batch', 'anthropic', 'haiku', 'p5', 't9', 's5', true,
		'2026-11-09 10:00:00', 'ar', 'iraqi', 'arabic', true, 'mixed', -0.5, 0.75, 0.5,
		'[{"entity_id":"asiacell","name":"اسياسيل","type":"brand","sentiment":{"label":"negative","score":-0.5,"confidence":0.5},"aspect":"price","origin":"text"},{"name":"زين","type":"brand","sentiment":{"label":"neutral"},"origin":"image","matched_by":"ai","match_score":0.25}]',
		['services.internet', '@asiacell'], ['نت'], 'complaint', 'anger', 'mild', true, false, true, true, true, 2, false, 'paid', ['privacy'], ['asiacell', ''], ['zain']),
		('y2', 'youtube', 'yt:post:2', '2026-11-09 10:00:00', 1, 'audit', 'no hash', '', '', '', '', '', '', '', false, NULL, '', '', '', false, '', NULL, NULL, NULL,
		'', [], [], '', '', '', NULL, NULL, false, false, false, 0, true, '', [], [], [])`)

	a := &allowance{}
	seen := map[string]int{}
	steps, rows := 0, 0
	var post, audit Reading
	inSteps := map[string]int{}
	err := db.Readings(ctx, november, 30_000, a, func(rs []Reading) error {
		steps++
		rows += len(rs)
		for _, r := range rs {
			if s, ok := inSteps[r.ContentID]; ok && s != steps {
				t.Fatalf("%s is in two steps", r.ContentID)
			}
			inSteps[r.ContentID] = steps
			seen[r.Result.Sentiment]++
			switch r.ContentID {
			case "yt:post:1":
				post = r
			case "yt:post:2":
				audit = r
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen["neutral"] != 270_000 || seen["negative"] != 30_000 || rows != 300_002 {
		t.Errorf("%d rows, %v", rows, seen)
	}
	if steps < 7 || steps > 13 {
		t.Errorf("%d steps, want about 10", steps)
	}
	if a.used > 700_000 || a.used < 300_000 {
		t.Errorf("%d rows read there for 300,002 (estimated %d)", a.used, a.est)
	}
	h, _ := hex.DecodeString(hash)
	want := Reading{ContentID: "yt:post:1", Version: 3, InputHash: h, Route: "post", EntityIDs: []string{"asiacell", "", "zain"},
		Prov: core.Provenance{Lane: "batch", Provider: "anthropic", Model: "haiku", PromptVersion: "p5", TaxonomyVersion: "t9", SchemaVersion: "s5",
			Fallback: true, AnalyzedAt: time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC)},
		Result: core.Result{Lang: "ar", Dialect: "iraqi", Script: "arabic", CodeSwitch: true, Sentiment: "mixed", Score: -0.5, Confidence: 0.75,
			CalibratedConfidence: 0.5, Topics: []string{"services.internet", "@asiacell"}, Keywords: []string{"نت"}, Intent: "complaint", Emotion: "anger",
			Toxicity: "mild", Hate: true, Spam: true, Sarcasm: true, Urgent: true, PrivatePersonMentions: 2, AdType: "paid", Legal: []string{"privacy"},
			Entities: []core.Entity{{ID: "asiacell", Name: "اسياسيل", Type: "brand", Sentiment: "negative", Score: -0.5, Aspect: "price", Origin: "text"},
				{Name: "زين", Type: "brand", Sentiment: "neutral", Confidence: 0.25, Origin: "image"}}}}
	post.Prov.AnalyzedAt = post.Prov.AnalyzedAt.UTC()
	if !reflect.DeepEqual(post, want) {
		t.Errorf("read  %+v\nwant  %+v", post, want)
	}
	if !audit.Audit || audit.InputHash != nil || !audit.Result.Refused {
		t.Errorf("audit %+v", audit)
	}
	if err := db.Readings(ctx, Window{From: november.Until.AddDate(1, 0, 0), Until: november.Until.AddDate(1, 1, 0)}, 10, a, func([]Reading) error {
		t.Error("a reading of an empty month")
		return nil
	}); err != nil {
		t.Error(err)
	}
}
