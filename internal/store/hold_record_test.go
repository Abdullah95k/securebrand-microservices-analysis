package store

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// fill gives every field under v a value of its own.
func fill(v reflect.Value, n *int) {
	*n++
	switch v.Kind() {
	case reflect.String:
		v.SetString(fmt.Sprintf("نص <%d>", *n))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int32, reflect.Int64:
		v.SetInt(1<<30 + int64(*n))
	case reflect.Uint8:
		v.SetUint(uint64(*n%100 + 1))
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		for i := range v.Len() {
			fill(v.Index(i), n)
		}
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			v.Set(reflect.ValueOf(time.Date(2026, 12, 27, 5, 4, *n%60, 123456000, time.UTC)))
			return
		}
		for i := range v.NumField() {
			fill(v.Field(i), n)
		}
	default:
		panic("a field of a kind this test doesn't know: " + v.Type().String())
	}
}

// TestShortHolds: a held comment's record gives back the same comment,
// whether it is kept whole or short, whatever its fields; the short one of a
// plain comment is less than half as long.
func TestShortHolds(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	plain := func(change func(it *core.Item)) *core.Item {
		it := &core.Item{ContentID: "tt:comment:1", Platform: "tiktok", Kind: core.KindComment, SourceID: "tt:account:7", ThreadID: "tt:post:8", ParentID: "tt:post:8",
			AuthorKey: []byte("tt:account:9"), AuthorID: "tt:account:9", CreatedAt: at, ObservedAt: at.Add(time.Minute), Text: "السلام عليكم", LangHint: "ar",
			Status: core.StatusVisible, Version: 1_800_000_000_123_456, AuthorNameRead: true, Counted: true,
			Accounts: []core.Account{{ID: "tt:account:9", Platform: "tiktok", Handle: "someone", DisplayName: "شخص", URL: "https://www.tiktok.com/@someone"}}}
		change(it)
		return it
	}
	full := &core.Item{}
	n := 0
	fill(reflect.ValueOf(full).Elem(), &n)
	full.Status = core.StatusVisible
	items := map[string]*core.Item{
		"plain":           plain(func(*core.Item) {}),
		"every field":     full,
		"a reply":         plain(func(it *core.Item) { it.Kind, it.ParentID, it.Depth, it.Score = core.KindReply, "tt:comment:5", 1, 12 }),
		"no parent":       plain(func(it *core.Item) { it.ParentID = "" }),
		"hidden author":   plain(func(it *core.Item) { it.AuthorKey, it.AuthorID, it.Accounts = nil, "", nil }),
		"a hashed author": plain(func(it *core.Item) { it.AuthorKey, it.AuthorID = []byte(strings.Repeat("\xff\x00", 32)), "" }),
		"accounts": plain(func(it *core.Item) {
			it.Accounts = append(it.Accounts, core.Account{ID: "tt:account:3", Platform: "tiktok", Handle: "no.address"},
				core.Account{ID: "tt:account:4", Platform: "tiktok", URL: "https://vm.tiktok.com/x"},
				core.Account{ID: "ig:account:5", Platform: "instagram", Handle: "other", URL: "https://www.instagram.com/other/"},
				core.Account{ID: "ig:account:6", Platform: "instagram", Handle: "other2"}, core.Account{ID: "x", Handle: "nowhere"})
		}),
	}
	for name, it := range items {
		size := map[bool]int{}
		for _, short := range []bool{false, true} {
			if _, err := s.DB.Exec(ctx, `TRUNCATE analysis.comment_holds`); err != nil {
				t.Fatal(err)
			}
			hold(t, s, it, false, short)
			var rec []byte
			var n int
			if err := s.DB.QueryRow(ctx, `SELECT `+heldItem+`, pg_column_size(h.item) FROM analysis.comment_holds h`).Scan(&rec, &n); err != nil {
				t.Fatal(err)
			}
			got, err := readHold(rec)
			if err != nil {
				t.Fatal(err)
			}
			got.CreatedAt, got.ObservedAt = got.CreatedAt.UTC(), got.ObservedAt.UTC()
			if !reflect.DeepEqual(got, it) {
				t.Errorf("%s, short %v:\n got %+v\nwant %+v", name, short, got, it)
			}
			size[short] = n
		}
		if name == "plain" && size[true]*2 > size[false] {
			t.Errorf("%d bytes short, %d whole: want less than half", size[true], size[false])
		}
	}
}

// hold holds one comment.
func hold(t *testing.T, s *Store, it *core.Item, leftOut, short bool) {
	t.Helper()
	holdAt(t, s, it, leftOut, short, time.Now())
}

// holdAt holds one comment at a time.
func holdAt(t *testing.T, s *Store, it *core.Item, leftOut, short bool, now time.Time) {
	t.Helper()
	ctx := context.Background()
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		at, err := holdsPlace(ctx, tx, now, []string{it.ContentID})
		if err != nil {
			return err
		}
		b := &pgx.Batch{}
		if err := queueHold(b, it, leftOut, short, at); err != nil {
			return err
		}
		return tx.SendBatch(ctx, b).Close()
	}); err != nil {
		t.Fatal(err)
	}
}

// TestHeldAgain: a held comment sent again leaves its row as it is while
// nothing is new but the time it was seen and its score, and only with short
// holds; anything else is written.
func TestHeldAgain(t *testing.T) { bothHolds(t, testHeldAgain) }

func testHeldAgain(t *testing.T, s *Store) {
	ctx := context.Background()
	at := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	seen := 0
	send := func(leftOut, short bool, change func(it *core.Item)) (written bool) {
		t.Helper()
		row := func() (r string) {
			if err := s.DB.QueryRow(ctx, `SELECT coalesce(max(ctid::text), '') FROM analysis.comment_holds`).Scan(&r); err != nil {
				t.Fatal(err)
			}
			return r
		}
		seen++
		it := counted(comment("fb:comment:1", "نفس الكلام", at, "u1"), 0)
		it.ObservedAt = at.Add(time.Duration(seen) * time.Minute)
		it.Version = it.ObservedAt.UnixMicro() // as the collectors do
		change(it)
		before := row()
		hold(t, s, it, leftOut, short)
		return row() != before
	}
	same := func(*core.Item) {}
	for range 2 {
		if !send(false, false, same) {
			t.Fatal("a whole record wasn't written again")
		}
	}
	if !send(false, true, same) {
		t.Fatal("the first short one wasn't written")
	}
	if send(false, true, same) || send(false, true, func(it *core.Item) { it.Score = 7 }) {
		t.Fatal("written again with nothing new")
	}
	for what, change := range map[string]func(it *core.Item){
		"another text": func(it *core.Item) { it.Text = "كلام آخر" },
		"another post": func(it *core.Item) { it.ThreadID, it.ParentID = "fb:post:2", "fb:post:2" },
		"another name": func(it *core.Item) {
			it.Accounts = []core.Account{{ID: it.AuthorID, Platform: it.Platform, Handle: "new"}}
		},
	} {
		if !send(false, true, change) || !send(false, true, same) {
			t.Fatalf("%s wasn't written", what)
		}
	}
	if !send(true, true, same) || send(false, true, same) {
		t.Fatal("left out: written once, and kept")
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.comment_holds SET status = 'deleted'`); err != nil {
		t.Fatal(err)
	}
	if !send(false, true, same) || count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE status = 'visible'`) != 1 {
		t.Fatal("back after its deletion: not visible")
	}
}
