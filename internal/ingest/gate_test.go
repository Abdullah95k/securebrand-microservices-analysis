package ingest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func TestGateHysteresisAndPace(t *testing.T) {
	depth, counts := int64(0), 0
	var fail error
	clock := time.Unix(0, 0)
	g := &Gate{Max: 10, Resume: 5, Every: time.Second, now: func() time.Time { return clock },
		Depth: func(context.Context) (int64, error) { counts++; return depth, fail }}
	ctx := context.Background()
	step := func(d int64, advance time.Duration, want bool) {
		t.Helper()
		depth, clock = d, clock.Add(advance)
		if got := g.Full(ctx); got != want {
			t.Fatalf("depth %d: full %v, want %v", d, got, want)
		}
	}
	step(9, time.Second, false)
	step(10, time.Second, true)       // reaches the cap
	step(7, time.Second, true)        // below the cap but above resume: still full
	step(5, time.Second, false)       // down to resume
	step(9, time.Second, false)       // below the cap again
	step(12, time.Millisecond, false) // not recounted within Every
	if counts != 5 {
		t.Fatalf("counted %d times, want 5", counts)
	}
	step(12, time.Second, true)
	fail = errors.New("database down")
	step(0, time.Second, true) // an unknown depth keeps the last answer
}

// TestGatesShareOneCount: the comment and post gates, checked one after the
// other, count the queue once per check; a failed count isn't reused.
func TestGatesShareOneCount(t *testing.T) {
	counts := 0
	var fail error
	clock := time.Unix(0, 0)
	now := func() time.Time { return clock }
	depth := sharedDepth(func(context.Context) (int64, error) { counts++; return 12, fail }, 500*time.Millisecond, now)
	comments := &Gate{Max: 10, Resume: 5, Every: time.Second, now: now, Depth: depth}
	posts := &Gate{Max: 50, Resume: 40, Every: time.Second, now: now, Depth: depth}
	ctx := context.Background()
	for i := range 3 {
		clock = clock.Add(time.Second)
		if !comments.Full(ctx) || posts.Full(ctx) {
			t.Fatal("want comments full at 12, posts not")
		}
		if counts != i+1 {
			t.Fatalf("check %d: counted %d times, want %d", i+1, counts, i+1)
		}
	}
	fail = errors.New("database down")
	clock = clock.Add(time.Second)
	comments.Full(ctx)
	posts.Full(ctx)
	if counts != 5 {
		t.Fatalf("after a failed count: counted %d times, want 5 (the failure not reused)", counts)
	}
}

// TestPlannedOld: old comments of the sample find no room while the queue is at
// its cap, or, with HoldOld, whatever it holds, but for those that stay on the
// list; new ones only at the post cap, and posts never.
func TestPlannedOld(t *testing.T) {
	const followed = "fb:page:7"
	for _, x := range []struct {
		name                string
		hold, paused, aside bool
		sampleHeld          bool
		kind, source        string
		priority            int
		noRoom              bool
	}{
		{"old, with room", true, false, false, false, core.KindComment, "fb:page:1", core.PriorityHistory, false},
		{"old, at the cap", true, true, false, false, core.KindComment, "fb:page:1", core.PriorityHistory, true},
		{"old, set aside", true, false, true, false, core.KindComment, "fb:page:1", core.PriorityHistory, true},
		{"old, set aside, on a page followed", true, false, true, false, core.KindComment, followed, core.PriorityHistory, false},
		{"old, at the cap, on a page followed", true, true, true, false, core.KindComment, followed, core.PriorityHistory, true},
		{"new, set aside", true, false, true, false, core.KindComment, "fb:page:1", core.PriorityNormal, false},
		{"new, at the post cap", true, true, true, true, core.KindComment, "fb:page:1", core.PriorityNormal, true},
		{"an old post", true, true, true, true, core.KindPost, "fb:page:1", core.PriorityHistory, false},
		{"comments aren't held", false, true, true, false, core.KindComment, "fb:page:1", core.PriorityHistory, false},
	} {
		c := &Consumer{hold: x.hold, paused: x.paused, sampleHeld: x.sampleHeld, plan: func(*core.Item) store.Plan { return store.Plan{Priority: x.priority} }}
		if x.aside {
			c.holdOld = func(it *core.Item) bool { return it.SourceID != followed }
		}
		if got := c.planned(&core.Item{Kind: x.kind, SourceID: x.source}).NoRoom; got != x.noRoom {
			t.Errorf("%s: no room %v, want %v", x.name, got, x.noRoom)
		}
	}
}
