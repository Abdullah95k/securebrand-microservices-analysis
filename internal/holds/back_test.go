package holds

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

const (
	readBack = `SELECT concat_ws(' ', content_id, read_reason) FROM analysis.content_items ORDER BY 1`
	backRow  = `SELECT concat_ws('/', looked, known, missing, read, (done_at IS NOT NULL)::text) FROM analysis.comment_read_back ORDER BY share`
)

// TestBack: once the share goes up, the older comments it takes in are read
// from ClickHouse as part of the sample, those never read only, page by page,
// and once.
func TestBack(t *testing.T) {
	defer func(n int) { backBatch = n }(backBatch)
	backBatch = 2
	b := newBench(t)
	b.s.HoldsGo = true
	b.job.BackSince, b.job.BackBelow = b.at.Truncate(24*time.Hour).AddDate(0, 0, -40), 100
	// 0 is held here still; 1 was read and is here; 2 was read long ago and is
	// forgotten here; 3 was deleted; 4 is a month older; 5 is older than the day.
	for i := range 6 {
		it := b.item(fmt.Sprintf("fb:comment:%d", i), fmt.Sprintf("تعليق %d", i))
		switch i {
		case 0:
			b.ingest(it)
		case 1:
			it.ReadAs = core.ReadTop
			b.ingest(it)
		case 2:
			b.ch.readings[it.ContentID] = archive.NewStoredReading(1, []byte("x"))
		case 3:
			b.exec(`INSERT INTO analysis.comment_ranks (content_id, post_id, platform, score, counted_at) VALUES ($1, 'fb:post:1', 'facebook', -1, now())`, it.ContentID)
		case 4:
			it.ObservedAt = b.at.AddDate(0, 0, -35)
		case 5:
			it.ObservedAt = b.at.AddDate(0, 0, -50)
		}
		b.ch.items[it.ContentID] = it
	}
	tt := b.item("fb:comment:9", "نص")
	tt.ContentID, tt.Platform = "tt:comment:9", "tiktok"
	b.ch.items[tt.ContentID] = tt

	b.s.CommentShare = 0.0000001
	b.run(b.job.Back)
	b.want("a share that takes none in", b.ids(backRow), "[0/0/0/0/true]")
	b.want("read before", b.ids(readBack), "[fb:comment:1 top]")

	b.s.CommentShare = 1
	b.job.BackBelow = 1 // the one read waits for its reading
	b.run(b.job.Back)
	b.want("while others wait", b.ids(readBack), "[fb:comment:1 top]")
	b.job.BackBelow = 100
	b.run(b.job.Back)
	b.want("read", b.ids(readBack), "[fb:comment:0 sample fb:comment:1 top fb:comment:4 sample tt:comment:9 sample]")
	b.want("counted", b.ids(backRow), "[0/0/0/0/true 6/3/0/3/true]")
	b.want("held as read", b.ids(`SELECT content_id FROM analysis.comment_holds WHERE read_at IS NOT NULL ORDER BY 1`), "[fb:comment:0]")

	pages := b.ch.pages
	b.run(b.job.Back)
	if b.ch.pages != pages {
		t.Fatal("looked for again")
	}
}

// TestBackGoesOn: a run ends where the hour's rows do and the next goes on
// there; comments that wait in between are not read twice.
func TestBackGoesOn(t *testing.T) {
	defer func(n int) { backBatch = n }(backBatch)
	backBatch = 2
	b := newBench(t)
	b.job.BackSince, b.job.BackBelow = b.at.Truncate(24*time.Hour), 100
	b.s.CommentShare = 1
	for i := range 5 {
		it := b.item(fmt.Sprintf("fb:comment:%d", i), "نص")
		b.ch.items[it.ContentID] = it
	}
	b.now = b.now.Truncate(time.Hour)
	b.job.Rows = 7 // a page takes five
	b.run(b.job.Back)
	b.want("the first hour", b.ids(readBack), "[fb:comment:0 sample fb:comment:1 sample]")
	for range 8 {
		b.now = b.now.Add(time.Hour)
		b.run(b.job.Back)
	}
	b.want("in the end", b.ids(backRow), "[5/0/0/5/true]")
	var n int
	if err := b.s.DB.QueryRow(context.Background(), `SELECT count(*) FROM analysis.analysis_queue`).Scan(&n); err != nil || n != 5 {
		t.Fatalf("%d wait, %v", n, err)
	}
}
