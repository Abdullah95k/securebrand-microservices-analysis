package store

import (
	"context"
	"fmt"
	"time"
)

// Line is the money that pays a request: the day's budget, or a line of its
// own beside it, with an amount a day and a total. A request paid by a line
// carries its mark, so what the line has paid is counted from the requests
// themselves and outlives a restart and the day.
type Line string

const (
	LineDay  Line = ""     // analysis.budget
	LineOld  Line = "old"  // analysis.history.line: old posts and comments
	LineFull Line = "full" // analysis.comments.full.line: old comments of the set read in full
)

// LineMoney is a line's money: its amounts a day and in all (0: off), and
// what it has paid of each (LineSpend).
type LineMoney struct{ DailyUSD, TotalUSD, Today, Spent float64 }

// LineSpend is what a line has paid since day and in all, counted as
// SpendByRoute counts.
func (s *Store) LineSpend(ctx context.Context, line Line, day time.Time) (today, total float64, err error) {
	paid, ok := map[Line]string{LineOld: "old_line", LineFull: "full_line"}[line]
	if !ok {
		return 0, 0, fmt.Errorf("spend of line %q", line)
	}
	err = s.DB.QueryRow(ctx, `SELECT coalesce(sum(coalesce(cost_usd, est_cost_usd)) FILTER (WHERE created_at >= $1), 0)::float8,
			coalesce(sum(coalesce(cost_usd, est_cost_usd)), 0)::float8
		FROM analysis.provider_requests WHERE `+paid+` AND status <> 'failed'`, day).Scan(&today, &total)
	return today, total, err
}
