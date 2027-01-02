package store

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestLightReading: a comment that came with a light reading (the owner's
// D-232) is read by the same rules as every other one. Its ID decides whether
// the sample takes it, which stands for the comments held here unread, and it
// is only counted apart. Sent again without the mark, once its page is followed
// in full, it isn't read twice.
func TestLightReading(t *testing.T) { bothHolds(t, testLightReading) }

func testLightReading(t *testing.T, s *Store) {
	ctx := context.Background()
	s.CommentShare, s.CommentTop, s.ShortHolds = 0.10, 1, true
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	room := true
	readPlan := func(it *core.Item) Plan {
		p := plan(it)
		p.NoRoom = !room
		if it.Text == "زين العراق" {
			p.Read = core.ReadBrand
		}
		return p
	}
	version := int64(0)
	send := func(id, text, selection string, score int64) IngestStats {
		t.Helper()
		version++
		it := counted(comment(id, text, at, "u"+id), score)
		it.Version, it.ObservedAt, it.Selection = version, at.Add(time.Duration(version)*time.Minute), selection
		st, err := s.Ingest(ctx, []*core.Item{it}, readPlan)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	outs, drawn := outOfSample("fb:comment:a", 0.10, 1)
	out := outs[0]
	_, brand := outOfSample("fb:comment:b", 0.10, 0)
	_, full := outOfSample("fb:comment:c", 0.10, 0)
	if st := send(out, "تعليق", "top", 9); st.New != 0 || st.NotSampled != 1 || st.LeftOut != 0 || st.Light["top"] != 1 {
		t.Errorf("one outside the sample: %+v, want it held", st)
	}
	if st := send(drawn, "تعليق هادئ", "newest", 0); st.New != 1 || st.Reads[core.ReadSample] != 1 || st.Light["newest"] != 1 {
		t.Errorf("one of the sample: %+v, want it read as such", st)
	}
	if st := send(brand, "زين العراق", "top", 0); st.New != 1 || st.Reads[core.ReadBrand] != 1 || st.Light["top"] != 1 {
		t.Errorf("one that names a brand: %+v, want it read for that", st)
	}
	room = false
	if st := send(full, "تعليق جديد", "newest", 0); st.New != 0 || st.LeftOut != 1 || st.Light["newest"] != 1 {
		t.Errorf("one of the sample without room: %+v, want it held and counted as left out", st)
	}
	room = true
	if n := count(t, s, `SELECT sampled FROM analysis.comment_sample_daily WHERE platform = 'facebook'`); n != 3 {
		t.Errorf("%d counted as the sample's, want the three", n)
	}
	place := func(id string) int {
		return count(t, s, `SELECT old_order FROM analysis.analysis_queue WHERE content_id = $1`, id)
	}
	if place(drawn) != core.OldSample || place(brand) != core.OldSample {
		t.Errorf("places %d and %d, want the sample's", place(drawn), place(brand))
	}
	run, err := s.RankComments(ctx, 1, 1, 10, readPlan)
	if err != nil || run.Read["facebook"][core.ReadTop] != 1 || place(out) != core.OldComment {
		t.Fatalf("rank %+v (%v), want the loud one read", run, err)
	}
	// The page is followed in full.
	for _, id := range []string{out, drawn} {
		text := map[string]string{out: "تعليق", drawn: "تعليق هادئ"}[id]
		if st := send(id, text, "", 9); st.New != 0 || st.Unchanged != 1 || len(st.Light) != 0 {
			t.Errorf("sent again without the mark: %+v, want nothing new", st)
		}
	}
}
