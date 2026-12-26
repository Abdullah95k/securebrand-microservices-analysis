package store

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestTopicsCountsOwnReadings: a reading taken over from November is no new
// use of a proposed topic: only this database's own readings bring one to the
// curation.
func TestTopicsCountsOwnReadings(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	ids, err := s.ResolveTopics(ctx, [][]core.TopicProposal{{{EN: "Fuel shortage", Parent: "economy"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := ids[0][0]
	own := comment("fb:comment:own", "نص", at, "a")
	if _, err := s.Ingest(ctx, []*core.Item{own}, plan); err != nil {
		t.Fatal(err)
	}
	write(t, s, own, core.Result{Topics: []string{id}})
	for _, c := range []string{"fb:comment:1", "fb:comment:2", "fb:comment:3"} {
		it := comment(c, "نص "+c, at, "a")
		if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
			t.Fatal(err)
		}
		savePast(t, s, pastOf(it, 1, func(r *PastReading) { r.Result.Topics = []string{id} }))
		if st := takePast(t, s, c); st.Written != 1 {
			t.Fatalf("%s: %+v", c, st)
		}
	}
	rows, err := s.Topics(ctx, TopicCandidate, 1)
	if err != nil || len(rows) != 1 || rows[0].Seen != 1 {
		t.Fatalf("%+v %v, want one topic used once", rows, err)
	}
	if rows, err := s.Topics(ctx, TopicCandidate, 2); err != nil || len(rows) != 0 {
		t.Fatalf("%+v %v, want none", rows, err)
	}
}
