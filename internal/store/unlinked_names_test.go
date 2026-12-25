package store

import (
	"context"
	"testing"
	"time"
)

func TestUnlinkedNamesPlaces(t *testing.T) {
	for _, c := range []struct {
		why, name, text, page, post string
		want                        UnlinkedNames
	}{
		{"in the text", "ديمو تيل", "شبكة ديمو تيل ضعيفة", "", "", UnlinkedNames{InText: 1}},
		{"with an attached letter", "ديموتيل", "رحت لديموتيل اليوم", "", "", UnlinkedNames{InText: 1}},
		{"other letters, same word", "Demo-Tel", "demo tel is slow", "", "", UnlinkedNames{InText: 1}},
		{"in the text before the page", "Demotel", "demotel slow", "Demotel", "Demotel", UnlinkedNames{InText: 1}},
		{"the page's", "Demotel", "شبكتكم ضعيفة", "Demotel Iraq", "", UnlinkedNames{Page: 1}},
		{"longer than the page's", "Demotel Iraq", "شبكتكم ضعيفة", "Demotel", "", UnlinkedNames{Page: 1}},
		{"in the post", "Demotel", "نفس المشكلة", "Some News", "Demotel is down", UnlinkedNames{Context: 1}},
		{"translated", "Demotel", "ديموتيل ضعيفة", "", "", UnlinkedNames{Latin: 1}},
		{"tidied", "شركة ديموتيل للاتصالات", "ديموتيل ضعيفة", "", "", UnlinkedNames{Other: 1}},
		{"another Latin word", "Demotel Company", "demo app is slow", "", "", UnlinkedNames{Other: 1}},
		{"part of a word", "demo", "the demotel network", "", "", UnlinkedNames{Other: 1}},
		{"too short", "X", "X is slow", "", "", UnlinkedNames{Unusable: 1}},
	} {
		var got UnlinkedNames
		got.Add(c.name, c.text, c.page, c.post)
		c.want.Entries = 1
		if got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.why, got, c.want)
		}
	}
}

func TestUnlinkedNamesFromTheReadings(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.EnsureWindow(ctx, now, 1, 1); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	item := func(id, kind, thread, page, text string, at time.Time) {
		t.Helper()
		exec(`INSERT INTO analysis.content_items (created_at, content_id, platform, kind, source_id, source_name, thread_id, text, first_seen_at, last_seen_at)
			VALUES ($1, $2, 'facebook', $3, 'fb:page:1', nullif($4, ''), nullif($5, ''), $6, $1, $1)`, at, id, kind, page, thread, text)
		exec(`INSERT INTO analysis.content_index (content_id, created_at, text_hash, state) VALUES ($1, $2, '\x00', 'analyzed')`, id, at)
	}
	ord := 0
	mention := func(id, entity, typ, name, origin string, at time.Time) {
		t.Helper()
		ord++
		exec(`INSERT INTO analysis.entity_mentions (created_at, content_id, version, ord, day, platform, source_id, kind, entity_id, name, entity_type, sentiment, origin)
			VALUES ($1, $2, 1, $3, ($1::timestamptz)::date, 'facebook', 'fb:page:1', 'comment', nullif($4, ''), $5, $6, 'neutral', $7)`, at, id, ord, entity, name, typ, origin)
	}
	old := now.Add(-3 * time.Hour)
	item("post", "post", "", "Demotel", "عرض جديد من Shopdemo", now)
	mention("post", "", "organization", "Shopdemo", "text", now)
	item("c1", "comment", "post", "", "شبكتكم ضعيفة", now)
	mention("c1", "", "brand", "Demotel", "text", now)
	mention("c1", "", "brand", "Shopdemo", "text", now)
	mention("c1", "", "brand", "Otherbrand", "text", now)
	// Not counted: linked, a person, seen in a picture.
	mention("c1", "demotel", "brand", "Demotel", "text", now)
	mention("c1", "", "person_public", "Someone", "text", now)
	mention("c1", "", "brand", "Demotel", "image", now)
	item("c2", "comment", "gone", "", "ديموتيل", old)
	mention("c2", "", "product", "ديموتيل", "text", old)

	got, err := s.UnlinkedNames(ctx, now.Add(-24*time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	want := []UnlinkedNames{
		{Type: "brand", Entries: 3, Page: 1, Context: 1, Latin: 1},
		{Type: "product", Entries: 1, InText: 1},
		{Type: "organization", Entries: 1, InText: 1},
		{Type: "media_outlet"},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %+v, want %+v", got[i], want[i])
		}
	}
	// Only the newest, and only from the time asked for.
	if got, err = s.UnlinkedNames(ctx, now.Add(-24*time.Hour), 4); err != nil || got[1].Entries != 0 {
		t.Errorf("limit 4: %+v, %v; the oldest should be left out", got, err)
	}
	if got, err = s.UnlinkedNames(ctx, now.Add(-time.Hour), 100); err != nil || got[1].Entries != 0 || got[0].Entries != 3 {
		t.Errorf("since an hour ago: %+v, %v", got, err)
	}
}
