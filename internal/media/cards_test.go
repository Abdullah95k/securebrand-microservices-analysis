package media_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// Each switch asks its own question, stores and publishes its own field,
// and is recorded as its own version of the prompt; with both off, nothing
// of either is asked or kept. A video's thumbnail is never one.
func TestWorkerFindsScreenshotsAndCards(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		shots, cards bool
		version      string
	}{{false, false, ""}, {true, false, "+shot"}, {false, true, "+card"}, {true, true, "+shot+card"}} {
		st, w, fp, objs := setupWith(t, func(a *config.Analysis) {
			a.Media.Screenshots.Enabled, a.Media.NewsCards.Enabled = c.shots, c.cards
		})
		fp.Media = func(r provider.Request) string {
			// Only what it was asked for, as the schema makes it do.
			schema, err := json.Marshal(r.Schema)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(schema), `"shot"`); got != c.shots || strings.Contains(r.System, "\n- shot: ") != c.shots {
				t.Errorf("%+v: screenshots asked %v", c, got)
			}
			if got := strings.Contains(string(schema), `"card"`); got != c.cards || strings.Contains(r.System, "\n- card: ") != c.cards {
				t.Errorf("%+v: cards asked %v", c, got)
			}
			a := map[string]any{"ocr": "Example News: Network down in Basra. DOWNLOAD 1.5 Mbps", "desc": "x", "sent": "negative", "conf": 80, "topics": []string{"other"}}
			if c.shots {
				a["shot"] = []any{map[string]any{"kind": "speed_test", "name": "Net", "down": "1.5", "unit": "mbps", "conf": 90}}
			}
			if c.cards {
				a["card"] = []any{map[string]any{"kind": "news", "page": "Example News", "text": "Network down in Basra", "conf": 90}}
			}
			b, err := json.Marshal(a)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		const own, thumb = "tt:media:own", "yt:media:thumb"
		objs["b/"+own], objs["b/"+thumb] = pngBytes(t, 200, 100), pngBytes(t, 210, 100)
		th := contractJob(thumb, "thumbnail", "b2", 72*time.Hour)
		th.Platform, th.SourceID, th.OwnerContentID = "youtube", "yt:account:1", "yt:post:1"
		if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{contractJob(own, "content", "a1", 72*time.Hour), th}, "analysis"); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := w.Once(ctx); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := st.DB.Query(ctx, `SELECT payload FROM analysis.outbox WHERE topic = $1`, topics.AnalysisMedia)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for rows.Next() {
			var raw []byte
			var ev analysisv1.MediaAnalysis
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := proto.Unmarshal(raw, &ev); err != nil {
				t.Fatal(err)
			}
			if err := conformance.MediaAnalysis(&ev, conformance.Options{}); err != nil {
				t.Errorf("%+v: %v", c, err)
			}
			post := ev.GetMediaId() == own
			seen[ev.GetMediaId()] = true
			if s := ev.GetScreenshot(); (s != nil) != (c.shots && post) || s != nil && s.GetDownloadMbps() != 1.5 {
				t.Errorf("%+v: %s: screenshot %v", c, ev.GetMediaId(), s)
			}
			if n := ev.GetNewsCard(); (n != nil) != (c.cards && post) || n != nil && n.GetHeadline() != "Network down in Basra" {
				t.Errorf("%+v: %s: card %v", c, ev.GetMediaId(), n)
			}
			p := ev.GetProvenance()
			_, version, _ := strings.Cut(p.GetPromptVersion(), "+")
			_, schema, _ := strings.Cut(p.GetSchemaVersion(), "+")
			if want := strings.TrimPrefix(c.version, "+"); version != want || schema != want {
				t.Errorf("%+v: versions %s, %s", c, p.GetPromptVersion(), p.GetSchemaVersion())
			}
		}
		if len(seen) != 2 {
			t.Errorf("%+v: published %v", c, seen)
		}
		// The series break names the images' own version, not the comments'.
		if err := w.P.RecordModels(ctx); err != nil {
			t.Fatal(err)
		}
		for route, want := range map[string]string{core.RouteImage: prompt.PromptVersion + c.version, core.RouteComment: prompt.PromptVersion} {
			var got string
			if err := st.DB.QueryRow(ctx, `SELECT to_prompt FROM analysis.model_changes WHERE route = $1 ORDER BY id DESC LIMIT 1`, route).Scan(&got); err != nil || got != want {
				t.Errorf("%+v: %s recorded as %q (%v), want %q", c, route, got, err, want)
			}
		}
	}
}
