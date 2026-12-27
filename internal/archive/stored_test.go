package archive

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
)

// TestCommentsByID: a comment comes back from ClickHouse as the item its
// record from Kafka gives, the newest version of it; every text it had is
// known; a partial record counts for nothing; and no more is read than
// allowed.
func TestCommentsByID(t *testing.T) {
	admin, db := testDB(t)
	ctx := context.Background()
	if err := db.CheckComments(ctx); err == nil {
		t.Error("a table without the records passes the check")
	}
	admin("ALTER TABLE %[1]s.comments ADD COLUMN partial Bool, ADD COLUMN event String, ADD COLUMN event_proto String")
	if err := db.CheckComments(ctx); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	w := Window{From: day, Until: day.AddDate(0, 0, 1)}
	record := func(id, text string, version int64, at time.Time, partial bool) *contentv1.Comment {
		return &contentv1.Comment{
			Envelope: &contentv1.Envelope{EventId: fmt.Sprint(id, version), Id: id, Platform: "tt", Kind: "comment", Version: version,
				ObservedAt: timestamppb.New(at), Partial: partial},
			PostId: "tt:post:1", AccountId: "tt:account:1", ParentCommentId: "tt:comment:0", Depth: 1,
			Author: &contentv1.Author{Account: &contentv1.AccountRef{Id: "tt:account:9", Platform: "tt", Handle: "ali", DisplayName: "علي"}},
			Text: &contentv1.Text{Text: text, PlatformLanguage: "ar", Spans: []*contentv1.TextSpan{
				{Type: contentv1.SpanType_SPAN_TYPE_MENTION, Offset: 0, Length: 4, Unit: contentv1.OffsetUnit_OFFSET_UNIT_UTF16}}},
		}
	}
	put := func(m *contentv1.Comment, asBytes bool) {
		t.Helper()
		js, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		pb := ""
		if asBytes { // a field the writer didn't know: only the bytes are whole
			b, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			js, pb = []byte("{}"), string(b)
		}
		e := m.GetEnvelope()
		admin(`INSERT INTO %[1]s.comments VALUES (?, ?, 'comment', ?, ?, ?, ?, ?, ?, ?, ?)`, e.GetEventId(), e.GetPlatform(), e.GetId(),
			e.GetObservedAt().AsTime(), e.GetVersion(), m.GetPostId(), m.GetText().GetText(), e.GetPartial(), string(js), pb)
	}
	newest := record("tt:comment:1", "@ali بعد التعديل", 2, day.Add(2*time.Hour), false)
	other := record("tt:comment:2", "@ali مرحبا 🔥", 1, day.Add(time.Hour), false)
	put(record("tt:comment:1", "@ali قبل التعديل", 1, day.Add(time.Hour), false), false)
	put(newest, false)
	put(record("tt:comment:1", "", 3, day.Add(3*time.Hour), true), false)
	put(other, true)
	put(record("tt:comment:3", "", 1, day.Add(time.Hour), true), false)               // only a partial record
	put(record("tt:comment:4", "@ali أمس", 1, day.Add(-time.Hour), false), false)     // the day before
	put(record("tt:comment:5", "@ali لم يُطلب", 1, day.Add(time.Hour), false), false) // not asked for

	var read atomic.Uint64
	got, err := db.CommentsByID(ctx, []string{"tt:comment:1", "tt:comment:2", "tt:comment:3", "tt:comment:4", "fb:comment:1"}, w, 1000, &read)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Errorf("found %d, want 2", len(got))
	}
	for id, m := range map[string]*contentv1.Comment{"tt:comment:1": newest, "tt:comment:2": other} {
		if want := adapter.FromContractComment(m); !reflect.DeepEqual(got[id].Item, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", id, got[id].Item, want)
		}
	}
	one := got["tt:comment:1"]
	if !one.Has("@ali قبل التعديل") || !one.Has(" @ali بعد التعديل\n") || one.Has("@ali") || one.Has("") {
		t.Errorf("the texts of a comment with two versions: %d", len(one.texts))
	}
	if read.Load() == 0 {
		t.Error("the rows read weren't counted")
	}
	// The texts alone, with the running service's limits.
	db.Limits = LiveLimits
	texts, err := db.CommentTexts(ctx, []string{"tt:comment:1", "tt:comment:2", "tt:comment:3", "tt:comment:4", "fb:comment:1"}, w, 1000, &read)
	if err != nil {
		t.Fatal(err)
	}
	if one := texts["tt:comment:1"]; len(texts) != 2 || one.Version != 2 || !one.Has("@ali قبل التعديل") || !one.Has("@ali بعد التعديل") || one.Has("") {
		t.Errorf("the texts: %+v", texts)
	}
	if got, err := db.CommentTexts(ctx, []string{"tt:comment:1"}, w, 1, &read); !errors.Is(err, ErrTooManyRows) || got != nil {
		t.Errorf("texts read past the limit: %d, %v", len(got), err)
	}
	if got, err := db.CommentsByID(ctx, []string{"tt:comment:1"}, w, 1, &read); !errors.Is(err, ErrTooManyRows) || got != nil {
		t.Errorf("read past the limit: %d, %v", len(got), err)
	}
	admin(`INSERT INTO %[1]s.comments VALUES ('x', 'tt', 'comment', 'tt:comment:6', '2026-12-27 01:00:00', 1, 'tt:post:1', 'a', false, '{"text": ', '')`)
	if _, err := db.CommentsByID(ctx, []string{"tt:comment:6"}, w, 1000, &read); err == nil {
		t.Error("a record that can't be read passes")
	}
}
