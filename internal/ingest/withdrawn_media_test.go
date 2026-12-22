package ingest

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// Only a record without a value withdraws a file: one with a value, even an
// empty one (a message with no field set), is skipped, and one whose key
// isn't a media ID is passed over and counted.
func TestWithdrawnMediaReadsOnlyMissingValues(t *testing.T) {
	db := testenv.Postgres(t)
	if err := store.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	s := store.New(db, time.UTC)
	s.ErasureMode = config.ErasureRecord
	c := &WithdrawnMedia{store: s, consumer: "sb-analysis"}
	invalid := testutil.ToFloat64(ametrics.WithdrawnMedia.WithLabelValues("invalid"))
	if err := c.Handle(context.Background(), []*kgo.Record{
		{Key: []byte("tt:media:1"), Value: []byte{1}},
		{Key: []byte("tt:media:2"), Value: []byte{}},
		{Key: []byte("tt:media:3")},
		{Key: []byte("tt:account:4")},
		{Key: []byte("tt:media:")},
		{},
	}); err != nil {
		t.Fatal(err)
	}
	var id string
	var n int
	if err := db.QueryRow(context.Background(), `SELECT min(media_id), count(*) FROM analysis.withdrawn_media`).Scan(&id, &n); err != nil {
		t.Fatal(err)
	}
	if n != 1 || id != "tt:media:3" {
		t.Errorf("%d noted, first %s; want only tt:media:3", n, id)
	}
	if n := testutil.ToFloat64(ametrics.WithdrawnMedia.WithLabelValues("invalid")) - invalid; n != 3 {
		t.Errorf("%v invalid, want 3", n)
	}
}
