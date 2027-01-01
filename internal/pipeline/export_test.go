package pipeline

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// PollMax is pollMax for the external tests.
const PollMax = pollMax

// SetResultTimeout sets resultTimeout for a test and restores it after.
func SetResultTimeout(d time.Duration) (restore func()) {
	old := resultTimeout
	resultTimeout = d
	return func() { resultTimeout = old }
}

// SetClock sets the budget's clock for a test.
func (b *Budget) SetClock(now func() time.Time) { b.now = now }

// Pace is pace over requests given as from, to and tokens.
func Pace(at func(s int) time.Time, spans [][3]int) float64 {
	var times []answered
	for _, s := range spans {
		times = append(times, answered{start: at(s[0]), end: at(s[1]), tokens: s[2]})
	}
	return pace(times)
}

// RoundSize is roundSize for the external tests.
func (p *Pipeline) RoundSize(ctx context.Context, route string) (int, error) {
	return p.roundSize(ctx, route)
}

// PackedThreads are the threads of each request that Groups makes of the items.
func (p *Pipeline) PackedThreads(ctx context.Context, route string, cs []store.Claimed) (out []string) {
	for _, g := range p.Groups(ctx, route, cs) {
		var threads []string
		for _, it := range g.items {
			if !slices.Contains(threads, it.ThreadID) {
				threads = append(threads, it.ThreadID)
			}
		}
		out = append(out, strings.Join(threads, " "))
	}
	return out
}
