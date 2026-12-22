package media_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// A video that is probably Kurdish, by its post's text or its account's
// latest posts, is counted and transcribed as before; with skip_kurdish it
// gets no transcript, takes no speech-to-text slot and says so ("none").
func TestWorkerKurdishVideo(t *testing.T) {
	b, err := os.ReadFile(testVideo(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, text string
		kurdish    int // of the account's 10 latest posts
		skip       bool
		by         string
	}{
		{"a Sorani post, counted", "ئەمە زۆر باشە", 0, false, "post"},
		{"a Sorani post, skipped", "ئەمە زۆر باشە", 0, true, "post"},
		{"no text, a Kurdish account", "#hashtag 😂", 6, true, "account"},
		{"no text, half Kurdish", "#hashtag 😂", 5, true, ""},
		{"Arabic post, Kurdish account", "عرض جديد من الشركة اليوم في بغداد", 10, true, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, w, fp, objs := setupWith(t, func(a *config.Analysis) { a.Media.Video.SkipKurdish = c.skip })
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Second)
			post := &core.Item{ContentID: "tt:post:1", Platform: "tiktok", Kind: core.KindPost, SourceID: "tt:account:1", Version: 1,
				CreatedAt: now.Add(-time.Hour), ObservedAt: now, Text: c.text, Status: core.StatusVisible}
			if _, err := st.Ingest(ctx, []*core.Item{post}, w.P.Plan); err != nil {
				t.Fatal(err)
			}
			for i := range 10 {
				lang := "ar"
				if i < c.kurdish {
					lang = "ckb"
				}
				if _, err := st.DB.Exec(ctx, `INSERT INTO analysis.analyses (created_at, content_id, version, is_current, purpose, platform,
						source_id, kind, route, lane, provider, model, prompt_version, taxonomy_version, schema_version, input_hash,
						analyzed_at, lang, result)
					VALUES ($1, $2, 1, true, 'current', 'tiktok', 'tt:account:1', 'post', 'post', 'batch', 'test', 'm', 'p', 't', 's',
						'\x00', now(), $3, '{}')`, now.Add(-time.Duration(i+2)*time.Minute), fmt.Sprintf("tt:post:old%d", i), lang); err != nil {
					t.Fatal(err)
				}
			}
			objs["b/tt:media:v"] = b
			v := contractJob("tt:media:v", "content", "", time.Hour)
			v.Kind = "video"
			if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{v}, "analysis"); err != nil {
				t.Fatal(err)
			}
			calls := 0
			fp.Transcribing = func(context.Context) error { calls++; return nil }
			skipped := c.by != "" && c.skip
			outcome := "transcribed"
			if skipped {
				outcome = "no_transcript"
			}
			counted := func(by string) float64 {
				return testutil.ToFloat64(ametrics.KurdishVideos.WithLabelValues(by, outcome))
			}
			post0, account0 := counted("post"), counted("account")
			if _, err := w.Once(ctx); err != nil {
				t.Fatal(err)
			}
			var transcript, source string
			if err := st.DB.QueryRow(ctx, `SELECT coalesce(transcript, ''), coalesce(result->>'transcript_source', '')
				FROM analysis.media_analyses WHERE media_id = 'tt:media:v'`).Scan(&transcript, &source); err != nil {
				t.Fatal(err)
			}
			if skipped && (transcript != "" || source != "none" || calls != 0) || !skipped && (transcript == "" || calls != 1) {
				t.Errorf("transcript %q from %q, %d transcriptions", transcript, source, calls)
			}
			want := map[string]float64{c.by: 1}
			if p, a := counted("post")-post0, counted("account")-account0; p != want["post"] || a != want["account"] {
				t.Errorf("counted %v by post and %v by account, want %q", p, a, c.by)
			}
		})
	}
}
