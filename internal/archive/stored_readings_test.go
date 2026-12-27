package archive

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// TestReadingsByID: a reading is found by its version and its input, however
// ClickHouse writes the hash; an audit isn't one, nor is one made outside the
// window; and no more is read than allowed.
func TestReadingsByID(t *testing.T) {
	admin, db := testDB(t)
	db.Limits = LiveLimits
	ctx := context.Background()
	day := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	w := Window{From: day, Until: day.AddDate(0, 0, 1)}
	put := func(id string, version int64, hash, purpose string, at time.Time) {
		t.Helper()
		admin(`INSERT INTO %[1]s.item_analysis (event_id, platform, id, version, observed_at, input_hash, purpose) VALUES (?, 'fb', ?, ?, ?, ?, ?)`,
			id+hash+purpose, id, version, at, hash, purpose)
	}
	put("fb:comment:1", 7, "0a0b", "live", day.Add(time.Hour))
	put("fb:comment:1", 8, "0A0C", "backfill", day.Add(2*time.Hour))
	put("fb:comment:1", 9, "0d", "audit", day.Add(2*time.Hour))
	put("fb:comment:1", 6, "0e", "live", day.Add(-time.Hour))
	put("fb:comment:2", 1, "0f", "audit", day.Add(time.Hour))
	put("fb:comment:3", 1, "0f", "live", day.Add(time.Hour)) // not asked for

	var read atomic.Uint64
	got, err := db.ReadingsByID(ctx, []string{"fb:comment:1", "fb:comment:2", "fb:comment:4"}, w, 1000, &read)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || read.Load() == 0 {
		t.Errorf("found %d, want 1, with %d rows read", len(got), read.Load())
	}
	r := got["fb:comment:1"]
	for _, x := range []struct {
		version int64
		hash    []byte
		has     bool
		input   bool
	}{
		{7, []byte{0x0a, 0x0b}, true, true},
		{8, []byte{0x0a, 0x0c}, true, true},
		{8, []byte{0x0a, 0x0b}, false, true}, // another version of it
		{7, []byte{0x0b}, false, false},      // the end of a hash isn't one
		{9, []byte{0x0d}, false, false},
		{6, []byte{0x0e}, false, false},
	} {
		if r.Has(x.version, x.hash) != x.has || r.HasInput(x.hash) != x.input {
			t.Errorf("version %d, input %x: %v and %v, want %v and %v", x.version, x.hash, r.Has(x.version, x.hash), r.HasInput(x.hash), x.has, x.input)
		}
	}
	if one := NewStoredReading(7, []byte{0x0a, 0x0b}); !slices.Contains(r.keys, one.keys[0]) || got["fb:comment:2"].HasInput([]byte{0x0f}) {
		t.Errorf("%+v beside %+v", one, r)
	}
	if got, err := db.ReadingsByID(ctx, []string{"fb:comment:1"}, w, 1, &read); !errors.Is(err, ErrTooManyRows) || got != nil {
		t.Errorf("read past the limit: %d, %v", len(got), err)
	}
}
