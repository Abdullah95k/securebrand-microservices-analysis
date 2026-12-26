package archive

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

// TestTopics: each topic as its newest decision in the window left it.
func TestTopics(t *testing.T) {
	admin, db := testDB(t)
	admin(`INSERT INTO %[1]s.topic_updates (event_id, id, observed_at, version, parent_id, name_en, name_ar, topic_status, merged_into) VALUES
		('a:1', 'other.a', '2026-11-10 00:00:00', 1, 'other', 'A', 'أ', 'active', ''),
		('b:1', 'other.b', '2026-11-10 00:00:00', 1, 'other', 'B', '', 'active', ''),
		('b:2', 'other.b', '2026-11-12 00:00:00', 2, 'other', 'B', '', 'merged', 'other.a'),
		('b:2', 'other.b', '2026-11-12 00:00:00', 2, 'other', 'B', '', 'merged', 'other.a'),
		('c:2', 'other.c', '2026-11-12 00:00:00', 2, 'other', 'C', '', 'rejected', ''),
		('a:3', 'other.a', '2026-12-25 00:00:00', 3, 'other', 'A', '', 'rejected', ''),
		('d:3', 'other.d', '2026-12-25 00:00:00', 3, 'other', 'D', '', 'active', ''),
		('e:1', 'other.e', '2026-10-31 23:00:00', 1, 'other', 'E', '', 'active', '')`)
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	got, err := db.Topics(context.Background(), Window{From: day(11, 1), Until: day(12, 20)})
	if err != nil {
		t.Fatal(err)
	}
	want := []taxonomy.Decided{{ID: "other.a", Parent: "other", EN: "A", AR: "أ", Status: taxonomy.Active},
		{ID: "other.b", Parent: "other", EN: "B", Status: taxonomy.Merged, Into: "other.a"},
		{ID: "other.c", Parent: "other", EN: "C", Status: taxonomy.Rejected}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read %+v\nwant %+v", got, want)
	}
}
