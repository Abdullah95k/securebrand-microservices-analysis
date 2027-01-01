package archive

import (
	"errors"
	"sync/atomic"
	"time"
)

// Hour keeps what is read in ClickHouse within an amount of rows an hour. The
// zero value is ready.
type Hour struct {
	from time.Time
	used uint64
}

// Ask puts a question within the hour's rows; false: they don't suffice.
func (h *Hour) Ask(now time.Time, most uint64, q func(rows uint64, read *atomic.Uint64) error) (bool, error) {
	if now.Sub(h.from) >= time.Hour {
		h.from, h.used = now, 0
	}
	if h.used >= most {
		return false, nil
	}
	left := most - h.used
	var read atomic.Uint64
	err := q(left, &read)
	h.used += read.Load()
	if errors.Is(err, ErrTooManyRows) && left < most {
		h.used = most // the next hour has room for it
		return false, nil
	}
	return err == nil, err
}
