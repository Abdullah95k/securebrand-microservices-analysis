package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// TestOlderReadingIsIgnored: fbs's envelope.version is the reading's time
// and only rises per item. A contract copy at or below the stored version
// (a redelivery, or a backfill of an older scrape such as the pilot's)
// changes nothing and isn't queued or counted in the sample; a newer one
// with other text is an edit as usual; an item stored from fbs's own topics
// (version 0) isn't compared.
func TestOlderReadingIsIgnored(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	reading := func(version int64, text string) *core.Item {
		c := comment("fb:comment:9", text, at, "a")
		c.Version, c.ObservedAt = version, at
		return c
	}
	if _, err := s.Ingest(ctx, []*core.Item{reading(1_731_300_000_000_000, "الخدمة ممتازة اليوم")}, plan); err != nil {
		t.Fatal(err)
	}
	// Analysed meanwhile: off the queue.
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.analysis_queue`); err != nil {
		t.Fatal(err)
	}
	received := func() int {
		return count(t, s, `SELECT coalesce(sum(received), 0)::int FROM analysis.comment_sample_daily`)
	}
	before := received()
	for _, c := range []struct {
		name    string
		version int64
		text    string
	}{
		{"an older reading with other text", 1_730_500_000_000_000, "الخدمة سيئة"},
		{"the same reading again", 1_731_300_000_000_000, "الخدمة ممتازة اليوم"},
	} {
		st, err := s.Ingest(ctx, []*core.Item{reading(c.version, c.text)}, plan)
		if err != nil {
			t.Fatal(err)
		}
		if st.Stale != 1 || st.Edited != 0 || st.Unchanged != 0 || st.New != 0 {
			t.Fatalf("%s: stats %+v, want it stale", c.name, st)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = 'fb:comment:9' AND text = 'الخدمة ممتازة اليوم'`); n != 1 {
		t.Fatal("an older reading replaced the stored text")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue`); n != 0 {
		t.Fatal("a stale copy was queued")
	}
	if received() != before {
		t.Fatal("a stale copy was counted in the comment sample")
	}
	// A newer reading with other text: an edit, queued again.
	st, err := s.Ingest(ctx, []*core.Item{reading(1_731_400_000_000_000, "الخدمة سيئة الآن")}, plan)
	if err != nil {
		t.Fatal(err)
	}
	if st.Edited != 1 || st.Stale != 0 {
		t.Fatalf("newer reading: stats %+v, want an edit", st)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = 'fb:comment:9' AND content_version = 1731400000000000`); n != 1 {
		t.Fatal("the newer reading's version wasn't stored")
	}
	// An item from fbs's own topics (version 0) has nothing to compare:
	// its contract copy goes on as before (here: unchanged, taking the
	// contract's version).
	fb := comment("fb:comment:10", "تعليق من المسار القديم", at, "b")
	if _, err := s.Ingest(ctx, []*core.Item{fb}, plan); err != nil {
		t.Fatal(err)
	}
	contract := *fb
	contract.Version = 1_730_500_000_000_000
	if st, err := s.Ingest(ctx, []*core.Item{&contract}, plan); err != nil || st.Unchanged != 1 || st.Stale != 0 {
		t.Fatalf("contract copy of an fb.* item: stats %+v, %v", st, err)
	}
}

// TestOlderReadingKeepsDeletionsAndErasure: the version rule is for
// readings of the text: a deletion still marks the item deleted, whatever
// its version.
func TestOlderReadingKeepsDeletions(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	c := comment("fb:comment:11", "تعليق", at, "a")
	c.Version = 1_731_300_000_000_000
	if _, err := s.Ingest(ctx, []*core.Item{c}, plan); err != nil {
		t.Fatal(err)
	}
	del := *c
	del.Status, del.Version = core.StatusDeleted, 1_731_300_000_000_000
	if st, err := s.Ingest(ctx, []*core.Item{&del}, plan); err != nil || st.Deleted != 1 {
		t.Fatalf("deletion: stats %+v, %v", st, err)
	}
}

// TestCaptionsOnlyVersionIsNotAnalysed: a newer version of a post whose
// only change is its captions (fbs adds a video's captions later) is
// unchanged: not queued or paid for again; its captions are kept for the
// video's transcript, and its version too, so an older reading after it is
// stale.
func TestCaptionsOnlyVersionIsNotAnalysed(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	post := func(version int64, captions string) *core.Item {
		return &core.Item{ContentID: "fb:post:77", Platform: "facebook", Kind: core.KindPost, SourceID: "fb:page:1",
			CreatedAt: at, ObservedAt: at, Text: "فيديو العرض الجديد", MediaIDs: []string{"fb:media:1"}, Status: core.StatusVisible,
			Version: version, Captions: captions, CaptionsLang: "ar", CaptionsSource: "platform_asr"}
	}
	if _, err := s.Ingest(ctx, []*core.Item{post(1_731_300_000_000_000, "")}, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.analysis_queue`); err != nil { // analysed meanwhile
		t.Fatal(err)
	}
	st, err := s.Ingest(ctx, []*core.Item{post(1_731_300_600_000_000, "مرحبا بكم في العرض الجديد")}, plan)
	if err != nil {
		t.Fatal(err)
	}
	if st.Unchanged != 1 || st.Edited != 0 {
		t.Fatalf("captions-only version: stats %+v, want unchanged", st)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue`); n != 0 {
		t.Fatal("a captions-only version was queued for analysis")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = 'fb:post:77'
		AND captions = 'مرحبا بكم في العرض الجديد' AND content_version = 1731300600000000`); n != 1 {
		t.Fatal("the captions or the newer version weren't kept")
	}
	// A reading between the two, with other text, is older than the stored
	// version: stale.
	older := post(1_731_300_300_000_000, "")
	older.Text = "نص قديم"
	if st, err := s.Ingest(ctx, []*core.Item{older}, plan); err != nil || st.Stale != 1 {
		t.Fatalf("older reading after the captions version: stats %+v, %v", st, err)
	}
}

// TestNewFilesAreNoEdit: a newer version that says what the stored one said,
// with other pictures or videos in its record (fbs names a single photo's file
// since January 2027), is not read or paid for again: not once it was read, nor
// while its request is under way, which stays as it is. Other text is an edit,
// with the same files or others.
func TestNewFilesAreNoEdit(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	version := int64(1_731_300_000_000_000)
	send := func(id, text string, media ...string) IngestStats {
		t.Helper()
		version += 1_000_000
		it := comment(id, text, at, "a")
		if strings.HasPrefix(id, "fb:post:") {
			it.Kind, it.ThreadID = core.KindPost, id
		}
		it.Version, it.MediaIDs = version, media
		st, err := s.Ingest(ctx, []*core.Item{it}, plan)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	for _, id := range []string{"fb:post:78", "fb:comment:78"} {
		for _, files := range [][2][]string{{nil, {"fb:media:1"}}, {{"fb:media:1"}, {"fb:media:2", "fb:media:3"}}, {{"fb:media:1"}, nil}} {
			exec(t, s, `DELETE FROM analysis.analysis_queue`)
			exec(t, s, `DELETE FROM analysis.content_index`)
			exec(t, s, `DELETE FROM analysis.content_items`)
			if st := send(id, "افتتاح الجسر الجديد", files[0]...); st.New != 1 {
				t.Fatalf("%s: stats %+v, want new", id, st)
			}
			// Its request is under way.
			exec(t, s, `UPDATE analysis.analysis_queue SET lease_until = now() + interval '1 hour', request_id = gen_random_uuid(), attempts = 1`)
			const same = `SELECT count(*) FROM analysis.content_index i JOIN analysis.content_items c USING (created_at, content_id)
				WHERE i.text_hash = $1 AND coalesce(c.media_ids, '{}') = coalesce($2::text[], '{}') AND c.content_version = $3 AND c.edit_count = 0`
			kind := core.KindComment
			if strings.HasPrefix(id, "fb:post:") {
				kind = core.KindPost
			}
			hash := textnorm.InputHash(kind, "افتتاح الجسر الجديد", files[0])
			if st := send(id, "افتتاح  الجسر الجديد", files[1]...); st.NewFiles != 1 || st.Edited+st.Unchanged+st.New != 0 {
				t.Fatalf("%s, files %v: stats %+v, want new files", id, files, st)
			}
			if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue WHERE request_id IS NOT NULL AND lease_until > now() AND attempts = 1`); n != 1 {
				t.Fatalf("%s: its request was given up", id)
			}
			if n := count(t, s, same, hash, files[0], version); n != 1 {
				t.Fatalf("%s: what its request is compared with changed, or its version wasn't kept", id)
			}
			// Read, and sent once more.
			exec(t, s, `DELETE FROM analysis.analysis_queue`)
			exec(t, s, `UPDATE analysis.content_index SET state = 'analyzed', analyzed_hash = text_hash`)
			if st := send(id, "افتتاح الجسر الجديد", files[1]...); st.NewFiles != 1 || st.Edited != 0 {
				t.Fatalf("%s, read: stats %+v, want new files", id, st)
			}
			if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue`); n != 0 {
				t.Fatalf("%s: queued again for its files alone", id)
			}
			// Other text, with the files of the first version or the second's.
			for i, media := range files {
				exec(t, s, `DELETE FROM analysis.analysis_queue`)
				if st := send(id, fmt.Sprint("تأجيل افتتاح الجسر ", i), media...); st.Edited != 1 || st.NewFiles != 0 {
					t.Fatalf("%s, other text: stats %+v, want an edit", id, st)
				}
				if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue WHERE reason = 'edit'`); n != 1 {
					t.Fatalf("%s: an edit wasn't queued", id)
				}
				// The edit took its files along: the same again is unchanged.
				if st := send(id, fmt.Sprint("تأجيل افتتاح الجسر ", i), media...); st.Unchanged != 1 {
					t.Fatalf("%s, the edit again: stats %+v, want unchanged", id, st)
				}
			}
		}
	}
}
