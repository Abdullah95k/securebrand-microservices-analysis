package store

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestLightReading: a comment that came with a light reading (the owner's
// D-232) is never drawn for the sample, whatever its ID says. It is read among
// its post's top comments, in their place in the queue, or when it names a
// brand; any other is held, and remembers what it is. Sent again without the
// mark, once its page is followed in full, it is drawn as any other.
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
	// All four are in the sample by their IDs.
	_, loud := outOfSample("fb:comment:a", 0.10, 0)
	_, quiet := outOfSample("fb:comment:b", 0.10, 0)
	_, brand := outOfSample("fb:comment:c", 0.10, 0)
	_, newest := outOfSample("fb:comment:d", 0.10, 0)
	if st := send(loud, "تعليق", "top", 9); st.New != 0 || st.NotSampled != 1 || st.LeftOut != 0 || st.Light["top"] != 1 {
		t.Errorf("a top one: %+v, want it held", st)
	}
	if st := send(quiet, "تعليق هادئ", "top", 0); st.New != 0 || st.NotSampled != 1 {
		t.Errorf("one without likes: %+v, want it held", st)
	}
	if st := send(brand, "زين العراق", "top", 0); st.New != 1 || st.Reads[core.ReadBrand] != 1 {
		t.Errorf("one that names a brand: %+v, want it read", st)
	}
	room = false // one of the sample would be left out now
	if st := send(newest, "تعليق جديد", "newest", 0); st.New != 0 || st.NotSampled != 1 || st.LeftOut != 0 || st.Light["newest"] != 1 {
		t.Errorf("a newest one: %+v, want it held, and not left out of the sample", st)
	}
	room = true
	if n := count(t, s, `SELECT sampled FROM analysis.comment_sample_daily WHERE platform = 'facebook'`); n != 0 {
		t.Errorf("%d counted as the sample's", n)
	}
	// Older ones that the sample takes in later (ReadSample) leave them out too.
	back := counted(comment(quiet, "تعليق هادئ", at, "u"+quiet), 0)
	back.Version, back.Selection = version, "top"
	if _, err := s.ReadFetched(ctx, []*core.Item{back}, core.ReadSample, readPlan); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items`); n != 1 {
		t.Errorf("%d read, want the one that names a brand alone", n)
	}

	run, err := s.RankComments(ctx, 1, 1, 10, readPlan)
	if err != nil || run.Read["facebook"][core.ReadTop] != 1 {
		t.Fatalf("rank %+v (%v), want the loud one read", run, err)
	}
	place := func(id string) int {
		return count(t, s, `SELECT old_order FROM analysis.analysis_queue WHERE content_id = $1`, id)
	}
	if place(loud) != core.OldComment || place(brand) != core.OldComment {
		t.Errorf("places %d and %d, want those outside the sample", place(loud), place(brand))
	}

	// The page is followed in full: the quiet one is drawn, the loud one has
	// been read already.
	if st := send(quiet, "تعليق هادئ", "", 0); st.New != 1 || st.Reads[core.ReadSample] != 1 || len(st.Light) != 0 {
		t.Errorf("sent again without the mark: %+v, want it read by the sample", st)
	}
	if place(quiet) != core.OldSample {
		t.Errorf("place %d, want the sample's", place(quiet))
	}
	if st := send(loud, "تعليق", "", 9); st.New != 0 || st.Unchanged != 1 {
		t.Errorf("one read already, sent again: %+v, want nothing new", st)
	}

	// Where every comment is read, these are too.
	s.CommentShare = 1
	if st := send(newest, "تعليق جديد", "newest", 0); st.New != 1 {
		t.Errorf("with a share of 1: %+v, want it read", st)
	}
}
