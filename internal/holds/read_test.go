package holds

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func (c *clickHouse) ReadingsByID(_ context.Context, ids []string, w archive.Window, rows uint64, read *atomic.Uint64) (map[string]archive.StoredReadings, error) {
	if err := c.cost(ids, w, rows, read); err != nil {
		return nil, err
	}
	out := map[string]archive.StoredReadings{}
	for _, id := range ids {
		if r, ok := c.readings[id]; ok {
			out[id] = r
		}
	}
	return out, nil
}

// read has the comments read, and ClickHouse have them with their readings.
func (b *bench) read(items ...*core.Item) {
	b.Helper()
	ctx := context.Background()
	b.s.CommentShare = 1
	b.ingest(items...)
	for _, it := range items {
		req := uuid.New()
		if err := b.s.StartRequest(ctx, store.RequestRow{ID: req, Route: core.RouteComment, Lane: core.LaneBatch, Provider: "fake", Model: "m",
			ContentIDs: []string{it.ContentID}, InputHashes: [][]byte{it.InputHash()}}); err != nil {
			b.Fatal(err)
		}
		ws, err := b.s.WriteResults(ctx, []store.ItemResult{{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(), Result: core.Result{Sentiment: "neutral"},
			Prov: core.Provenance{Provider: "fake", Model: "m", PromptVersion: "p3", TaxonomyVersion: "tax-v1", SchemaVersion: "s3",
				Lane: core.LaneBatch, AnalyzedAt: b.at.Add(time.Hour)}}}, store.RequestOutcome{ID: req})
		if err != nil || ws.Written != 1 {
			b.Fatalf("write %s: %+v %v", it.ContentID, ws, err)
		}
		var version int64
		if err := b.s.DB.QueryRow(ctx, `SELECT analysis_version FROM analysis.content_index WHERE content_id = $1`, it.ContentID).Scan(&version); err != nil {
			b.Fatal(err)
		}
		b.ch.texts[it.ContentID] = archive.NewStoredTexts(it.Version, it.Text)
		b.ch.readings[it.ContentID] = archive.NewStoredReading(version, it.InputHash())
	}
}

const (
	readIDs = `SELECT content_id FROM analysis.content_index ORDER BY 1`
	passes  = `SELECT concat_ws('/', comments, there, no_comment, no_reading, recent, recent_open, gone, ended_at IS NOT NULL) FROM analysis.read_comment_passes ORDER BY started_at`
)

func (b *bench) five() {
	b.Helper()
	var items []*core.Item
	for i := range 5 {
		items = append(items, b.item(fmt.Sprintf("fb:comment:%d", i), fmt.Sprintf("تعليق %d", i)))
	}
	b.read(items...)
}

// TestReadCheckOnly: without drop the comments that were read are looked up
// and counted, and none goes.
func TestReadCheckOnly(t *testing.T) {
	b := newBench(t)
	b.five()
	delete(b.ch.texts, "fb:comment:1")
	delete(b.ch.readings, "fb:comment:2")
	b.now = b.at.Add(3 * time.Hour)
	b.run(b.job.Leave)
	b.want("before their time", b.ids(passes), "[0/0/0/0/0/0/0/t]")

	b.now = b.at.Add(16 * time.Hour)
	b.run(b.job.Leave)
	b.want("looked up", b.ids(passes), "[0/0/0/0/0/0/0/t 5/3/1/1/5/2/0/t]")
	b.want("still here", b.ids(readIDs), "[fb:comment:0 fb:comment:1 fb:comment:2 fb:comment:3 fb:comment:4]")
	for i, w := range b.ch.windows {
		// The comments are looked for since they were seen, their readings
		// since they were made, an hour later: on the next day in the last
		// hour of a UTC day.
		if w.From.After(b.at.Add(time.Duration(i%2)*time.Hour)) || !w.Until.After(b.now) {
			t.Errorf("question %d looked in %v", i, w)
		}
	}
	if age, open := testutil.ToFloat64(ametrics.ReadPassAge), testutil.ToFloat64(ametrics.ReadOpenShare); age != 0 || open != 0.4 {
		t.Errorf("age %v, open share %v, want 0 and 0.4", age, open)
	}
	asked := b.ch.asked
	b.now = b.now.Add(11 * time.Hour)
	b.run(b.job.Leave)
	if age := testutil.ToFloat64(ametrics.ReadPassAge); b.ch.asked != asked || age != (11*time.Hour).Seconds() {
		t.Errorf("%d asked again, age %v", b.ch.asked-asked, age)
	}
}

// TestReadLeave: only what ClickHouse has leaves: the comment with this text or
// a newer record of it, and this very reading of it. What it lacks stays until
// a later pass finds it.
func TestReadLeave(t *testing.T) {
	b := newBench(t)
	b.job.DropRead, b.s.HoldsGo, b.s.ReadGoes, b.s.AudienceEdges, b.s.AudienceKeepDays = true, true, true, true, 35
	b.five()
	var items []*core.Item
	for i := 5; i < 9; i++ {
		items = append(items, b.item(fmt.Sprintf("fb:comment:%d", i), "نص"))
	}
	b.read(items...)
	hash := items[0].InputHash()
	delete(b.ch.texts, "fb:comment:0")                                                     // no comment
	b.ch.texts["fb:comment:1"] = archive.NewStoredTexts(b.at.UnixMicro(), "غيره")          // the same version with another text
	b.ch.texts["fb:comment:2"] = archive.NewStoredTexts(b.at.UnixMicro()+1, "بعد التعديل") // newer than here
	delete(b.ch.readings, "fb:comment:3")                                                  // no reading
	b.ch.readings["fb:comment:5"] = archive.NewStoredReading(1, hash)                      // an earlier reading of it
	b.ch.readings["fb:comment:6"] = archive.NewStoredReading(1, items[1].InputHash())      // the same, but taken over from there
	b.exec(`UPDATE analysis.analyses SET taken_from = 'x' WHERE content_id IN ('fb:comment:6', 'fb:comment:7')`)
	b.ch.readings["fb:comment:7"] = archive.NewStoredReading(1, []byte{1}) // taken over, of another text

	b.run(b.job.Leave)
	b.want("the pass", b.ids(passes), "[9/4/2/3/9/5/4/t]")
	const stays = "[fb:comment:0 fb:comment:1 fb:comment:3 fb:comment:5 fb:comment:7]"
	b.want("still here", b.ids(readIDs), stays)
	b.want("their readings", b.ids(`SELECT content_id FROM analysis.analyses ORDER BY 1`), stays)
	b.want("remembered", b.ids(`SELECT count(*) FROM analysis.audience_comments WHERE read_text IS NOT NULL`), "[4]")

	// The writer has caught up.
	b.ch.texts["fb:comment:0"] = archive.NewStoredTexts(b.at.UnixMicro(), "تعليق 0")
	b.now = b.now.Add(12 * time.Hour)
	b.run(b.job.Leave)
	b.want("still here", b.ids(readIDs), "[fb:comment:1 fb:comment:3 fb:comment:5 fb:comment:7]")
	b.want("passes", b.ids(passes), "[9/4/2/3/9/5/4/t 5/1/1/3/5/4/1/t]")
}

// TestReadPassGoesOn: a pass stops when the hour's rows are used up and goes on
// in the next hour where it stopped, also in another process; nothing leaves
// without having been looked up.
func TestReadPassGoesOn(t *testing.T) {
	b := newBench(t)
	b.job.DropRead, b.s.HoldsGo, b.s.ReadGoes = true, true, true
	b.five()
	b.job.Rows, b.ch.rows = 9, 1 // five texts, and not the five readings
	b.run(b.job.Leave)
	b.want("the first hour", b.ids(passes), "[0/0/0/0/0/0/0/f]")
	b.want("still here", b.ids(`SELECT count(*) FROM analysis.content_index`), "[5]")
	b.run(b.job.Leave)
	if b.ch.asked != 10 {
		t.Fatalf("%d asked for, want 10: the hour's rows were used up", b.ch.asked)
	}
	b.now = b.now.Add(time.Hour)
	b.job = &Job{Store: b.s, Keep: b.job.Keep, Rows: 10, DropRead: true, Plan: b.plan, Now: b.job.Now, Open: b.job.Open}
	b.run(b.job.Leave)
	b.want("the next hour", b.ids(passes), "[5/5/0/0/5/0/5/t]")
	b.want("still here", b.ids(readIDs), "[]")
	if n := testutil.ToFloat64(ametrics.ReadOpenShare); n != 0 {
		t.Errorf("open share %v", n)
	}
}

// TestReadWaitsForTheCount: a comment that was read waits for the keyword count
// of its day, and the pass begins when that has come.
func TestReadWaitsForTheCount(t *testing.T) {
	b := newBench(t)
	b.job.DropRead, b.job.Counted, b.s.HoldsGo, b.s.ReadGoes = true, true, true, true
	b.five()
	b.run(b.job.Leave)
	b.want("not counted", b.ids(passes), "[0/0/0/0/0/0/0/t]")
	b.now = b.now.Add(time.Hour)
	b.exec(`INSERT INTO analysis.keyword_discovery_days (day, items, matched, groups, terms, counted_at)
		VALUES (($1::timestamptz AT TIME ZONE 'Asia/Baghdad')::date, 1, 1, 1, 1, $2)`, b.at, b.now.Add(-time.Minute))
	b.run(b.job.Leave)
	b.want("counted", b.ids(passes), "[0/0/0/0/0/0/0/t 5/5/0/0/5/0/5/t]")
}
