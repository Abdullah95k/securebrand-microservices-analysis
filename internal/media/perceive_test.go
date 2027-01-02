package media_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// judging is a model's answer that judges, whatever it was asked.
func judging(provider.Request) string {
	b, _ := json.Marshal(map[string]any{
		"logos": []any{map[string]any{"name": "Zain", "id": "zain-iraq", "conf": 90}}, "ocr": strings.Repeat("نص ", 300), "desc": "A shop.",
		"labels": []string{"shop"}, "people": 0, "sent": "negative", "score": -60, "conf": 80, "topics": []string{"other"},
		"ents": []any{map[string]any{"name": "Basra", "type": "place", "id": "", "sent": "negative", "score": -60, "aspect": "general"}}, "flags": []string{"ad_own", "weapons"}})
	return string(b)
}

// published are the results on analysis.media.v1, by media ID.
func (e batchEnv) published(t *testing.T) map[string]*analysisv1.MediaAnalysis {
	t.Helper()
	rows, err := e.st.DB.Query(context.Background(), `SELECT payload FROM analysis.outbox WHERE topic = $1 ORDER BY id`, topics.AnalysisMedia)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]*analysisv1.MediaAnalysis{}
	for rows.Next() {
		var b []byte
		m := &analysisv1.MediaAnalysis{}
		if err := rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		if err := proto.Unmarshal(b, m); err != nil {
			t.Fatal(err)
		}
		out[m.MediaId] = m
	}
	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	return out
}

// TestPerceiveOnly: with media.perceive_only a file is asked what is in it,
// with its page's name and the platform's description of it, and nothing is
// stored or published as if somebody had judged it. Only the names found keep
// the mood toward them, while name_moods is on.
func TestPerceiveOnly(t *testing.T) {
	for _, moods := range []bool{true, false} {
		t.Run(map[bool]string{true: "names with moods", false: "names alone"}[moods], func(t *testing.T) { perceiveOnly(t, moods) })
	}
}

func perceiveOnly(t *testing.T, moods bool) {
	var asked []provider.Request
	e := newBatchEnv(t, func(c *config.Analysis) { c.Media.PerceiveOnly, c.Media.NameMoods = true, moods })
	e.fp.Media = func(r provider.Request) string {
		asked = append(asked, r)
		return judging(r)
	}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	post := &core.Item{ContentID: "tt:post:named", Platform: "tiktok", Kind: core.KindPost, SourceID: "tt:account:1", SourceName: "قناة المثال", ThreadID: "tt:post:named",
		CreatedAt: now.Add(-time.Hour), ObservedAt: now, Text: "عرض جديد", Status: core.StatusVisible, Version: 1}
	if _, err := e.st.Ingest(ctx, []*core.Item{post}, e.w.P.Plan); err != nil {
		t.Fatal(err)
	}
	add := func(id, owner, role, alt string) {
		t.Helper()
		j := contractJob(id, role, "", 72*time.Hour)
		j.OwnerContentID, j.AltText = owner, alt
		e.objs.objects["b/"+id] = pngBytes(t, 100+len(e.objs.objects), 100)
		if _, err := e.st.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
			t.Fatal(err)
		}
		e.work(t, 1)
		e.state(t, id, "done")
	}
	add("m1", "tt:post:named", "content", "Photo by Somebody Private on January 02, 2027. May be an image of a shop.")
	add("m2", "tt:account:1", "banner", "")
	add("m3", "tt:account:2", "banner", "") // nothing of it is here
	said := &core.Item{ContentID: "tt:comment:1", Platform: "tiktok", Kind: core.KindComment, SourceID: "tt:account:1", SourceName: "قناة المثال", ThreadID: "tt:post:named",
		CreatedAt: now.Add(-time.Minute), ObservedAt: now, Text: "شوفوا", Status: core.StatusVisible, Version: 1}
	if _, err := e.st.Ingest(ctx, []*core.Item{said}, e.w.P.Plan); err != nil {
		t.Fatal(err)
	}
	add("m4", "tt:comment:1", "attachment", "")
	if len(asked) != 4 {
		t.Fatalf("%d requests", len(asked))
	}
	r := asked[0]
	if !strings.HasPrefix(r.User, "page: قناة المثال\nalt: May be an image of a shop.\n") || !strings.Contains(r.User, "عرض جديد") || strings.Contains(r.User, "Somebody") {
		t.Errorf("the request says\n%s", r.User)
	}
	if strings.Contains(r.System, "TAXONOMY") || r.MaxTokens < prompt.PerceiveTokens {
		t.Errorf("%d letters of instructions, room for %d tokens", len(r.System), r.MaxTokens)
	}
	if !strings.Contains(asked[1].User, "page: قناة المثال") || strings.Contains(asked[2].User, "page:") {
		t.Errorf("banners:\n%s\n%s", asked[1].User, asked[2].User)
	}
	if !strings.Contains(asked[3].User, "page: قناة المثال (the image is in a comment there, not from the page itself)") || strings.Contains(r.User, "in a comment") {
		t.Errorf("a comment's:\n%s", asked[3].User)
	}
	var version, list, writing string
	var mood *string
	if err := e.st.DB.QueryRow(ctx, `SELECT prompt_version, taxonomy_version, text_in_image, NULLIF(result->>'sentiment', '') FROM analysis.media_analyses WHERE media_id = 'm1'`).
		Scan(&version, &list, &writing, &mood); err != nil {
		t.Fatal(err)
	}
	if !prompt.Perceived(version) || list != "" || len([]rune(writing)) < 800 || mood != nil {
		t.Errorf("stored under %q, list %q, %d letters of writing, mood %v", version, list, len([]rune(writing)), mood)
	}
	// A logo is only seen; the place was named, and spoken of.
	want := map[bool]string{true: "negative -60", false: "none 0"}[moods]
	if n := e.count(t, `SELECT count(*) FROM analysis.entity_mentions WHERE content_id = 'media:m1' AND name = 'Basra' AND sentiment || ' ' || round(score * 100) = $1 AND topics IS NULL`, want); n != 1 {
		t.Errorf("%d mentions of the place as %q", n, want)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.entity_mentions WHERE content_id = 'media:m1'`); n != 2 {
		t.Errorf("%d names, want the logo and the place", n)
	}
	m := e.published(t)["m1"]
	if m == nil {
		t.Fatal("not published")
	}
	if m.Sentiment != nil || len(m.Topics) > 0 || m.AdType != "" || len(m.Legal) != 1 || m.Legal[0] != "weapons" || len(m.Logos) != 1 || len(m.Entities) != 1 || (m.Entities[0].Sentiment != nil) != moods ||
		(m.Entities[0].Aspect != "") != moods || m.Provenance.TaxonomyVersion != "" || m.Provenance.PromptVersion != version {
		t.Errorf("published %v", m)
	}
}

// TestPerceiveSwitchedWhileInBatch: a batch's answer is read as it was asked
// for, whatever the setting says by then.
func TestPerceiveSwitchedWhileInBatch(t *testing.T) {
	for _, first := range []bool{false, true} {
		e := newBatchEnv(t, func(c *config.Analysis) { c.Media.PerceiveOnly = first })
		e.fp.Media = judging
		e.announce(t, "", "old1")
		e.work(t, 1)
		e.w.SendBatch(context.Background(), 0)
		e.w.P.Cfg.Media.PerceiveOnly = !first
		e.poll(t)
		e.state(t, "old1", "done")
		m := e.published(t)["old1"]
		if m == nil || prompt.Perceived(m.Provenance.PromptVersion) != first || (m.Sentiment == nil) != first || (len(m.Topics) == 0) != first || (m.Provenance.TaxonomyVersion == "") != first {
			t.Errorf("asked with the setting %v: %v", first, m)
		}
	}
}
