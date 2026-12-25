package pipeline

import (
	"context"
	"time"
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

// RoundSize is roundSize for the external tests.
func (p *Pipeline) RoundSize(ctx context.Context, route string) (int, error) {
	return p.roundSize(ctx, route)
}
