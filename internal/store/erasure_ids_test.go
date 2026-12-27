package store

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	contracts "github.com/abdullah95k/securebrand-contracts"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

const erFBRep = "fb:account:erased:r1"

// fbErasure is a request about a Facebook code, with the hash of a handle.
func fbErasure(code, handle string, aliases ...string) core.PersonalErasure {
	return core.PersonalErasure{RequestID: "r1", EventID: "e1", Subject: core.ErasureAccount, SubjectID: "fb:account:" + code, Platform: "fb",
		ReplacementID: erFBRep, OrderRef: "D-098/r1", RequestedAt: time.Now(), SubjectHandleHash: contracts.FacebookHandleSHA256(handle), SubjectAliases: aliases}
}

// writers are the writers of the stored comments, by the end of their IDs;
// each stands alike in the item, its analysis and its mentions.
func writers(t *testing.T, s *Store) map[string]string {
	t.Helper()
	out := map[string]string{}
	rows, err := s.DB.Query(context.Background(), `SELECT c.content_id, c.author_id FROM analysis.content_items c`)
	if err != nil {
		t.Fatal(err)
	}
	var id, author string
	if _, err := pgx.ForEachRow(rows, []any{&id, &author}, func() error {
		out[strings.TrimPrefix(id, "fb:comment:")] = strings.TrimPrefix(author, "fb:account:")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items c LEFT JOIN analysis.analyses a USING (created_at, content_id)
			LEFT JOIN analysis.entity_mentions m USING (created_at, content_id)
		WHERE c.author_key <> convert_to(c.author_id, 'UTF8') OR a.author_key <> c.author_key OR m.author_key <> c.author_key`); n != 0 {
		t.Fatalf("%d comments whose writer isn't the same everywhere", n)
	}
	return out
}

// TestEraseEveryIDOfAPerson: a Facebook person's erasure covers the ID it
// names, the other IDs it brings, and every writer with the handle; what
// comes later with the handle goes under the replacement. A comment's two
// writers are one person, whichever reading brings the replacement: the code
// is erased too, and no reading puts an author back. A page with the handle
// and everybody else keep their data, and no ID of the person stays.
func TestEraseEveryIDOfAPerson(t *testing.T) {
	s := facesStore(t)
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	s.AudienceEdges, s.CommentShare, s.CommentTop, s.ErasureMode = true, 1, 3, config.ErasureRecord
	s.ShortHolds = true
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	ingest := func(items ...*core.Item) {
		t.Helper()
		if _, err := s.Ingest(ctx, items, plan); err != nil {
			t.Fatal(err)
		}
	}
	items := []*core.Item{
		codeItem("subject", "pfbidS", "Some.One", "تعليق اول", at),
		codeItem("alias", "pfbidA", "", "تعليق ثاني", at),
		codeItem("handle", "pfbidH", "some.one", "تعليق ثالث", at),
		codeItem("number", "4242", "SomeOne", "تعليق رابع", at),
		codeItem("between", "pfbidB", "", "تعليق خامس", at),
		codeItem("other", "pfbidX", "some.one2", "تعليق شخص اخر", at),
		codeItem("page", "7", "some.one", "رد الصفحة", at), // the page itself, on its own post
	}
	const mentioned = "fb:account:55" // an account with the handle that wrote nothing here
	items[5].Accounts = append(items[5].Accounts, core.Account{ID: mentioned, Platform: "facebook", Handle: "some.one", DisplayName: "اسم"})
	ingest(items...)
	for _, it := range items {
		write(t, s, it, core.Result{})
	}
	s.CommentShare = 1e-9 // held, not read
	ingest(codeItem("held", "pfbidH2", "Some.One", "تعليق محجوز", at))
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE content_id = 'fb:comment:held'`); n != 1 {
		t.Fatal("the comment isn't held")
	}
	s.CommentShare = 1
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{{MediaID: "m1", OwnerContentID: "fb:account:pfbidA", Platform: "facebook",
		SourceID: "fb:account:7", Kind: "photo", Role: "profile_picture", Bucket: "b", Key: "k", AckFormat: "fb"}}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertCandidates(ctx, []core.Candidate{{Key: "fb|h", TargetPlatform: "fb", Handle: "Some.One", EventID: "c1", Record: []byte("x")},
		{Key: "ig|h", TargetPlatform: "ig", Handle: "some.one", EventID: "c2", Record: []byte("x")}}); err != nil {
		t.Fatal(err)
	}
	before := writers(t, s)

	// Kept, with nothing changed.
	req := fbErasure("pfbidS", "some.ONE", "fb:account:pfbidA", "fb:account:pfbidNeverSeen")
	for range 2 { // read again: kept once
		if _, err := s.ErasePersonal(ctx, req, "analysis"); err != nil {
			t.Fatal(err)
		}
	}
	if got := writers(t, s); !maps.Equal(got, before) {
		t.Fatalf("a kept request changed %v", got)
	}
	pending := func(want int) {
		t.Helper()
		if n, err := s.PendingErasures(ctx); err != nil || n != want {
			t.Fatalf("%d erasures wait (%v), want %d", n, err, want)
		}
	}
	pending(1)

	apply := func(want int) {
		t.Helper()
		if n, err := s.ApplyPendingErasures(ctx, 10, "analysis"); err != nil || n != want {
			t.Fatalf("%d applied (%v), want %d", n, err, want)
		}
		pending(0)
	}
	apply(1)
	want := map[string]string{"subject": "erased:r1", "alias": "erased:r1", "handle": "erased:r1", "number": "erased:r1",
		"between": "pfbidB", "other": "pfbidX", "page": "7"}
	if got := writers(t, s); !maps.Equal(got, want) {
		t.Fatalf("writers %v\nwant %v", got, want)
	}
	left := func(ids ...string) {
		t.Helper()
		for _, id := range ids {
			for _, c := range accountColumns {
				q := fmt.Sprintf(`SELECT count(*) FROM analysis.%s WHERE %s = '%s'`, c.table, c.column, id)
				if c.bytes {
					q = fmt.Sprintf(`SELECT count(*) FROM analysis.%s WHERE %s = convert_to('%s', 'UTF8')`, c.table, c.column, id)
				}
				if n := count(t, s, q); n != 0 {
					t.Errorf("%s is still in %s.%s", id, c.table, c.column)
				}
			}
		}
	}
	mine := []string{"fb:account:pfbidS", "fb:account:pfbidA", "fb:account:pfbidH", "fb:account:pfbidH2", "fb:account:4242", handleID(req.SubjectHandleHash)}
	left(mine...)
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE item::text LIKE '%pfbid%' OR item::text ILIKE '%some.one%'`); n != 0 {
		t.Error("the held comment still names the person")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.candidates WHERE candidate_key = 'fb|h'`); n != 0 {
		t.Error("the candidate with the handle is still there")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.candidates WHERE candidate_key = 'ig|h'`); n != 1 {
		t.Error("another platform's candidate went")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.accounts WHERE account_id IN ('fb:account:pfbidX', 'fb:account:pfbidB', 'fb:account:7')`); n != 3 {
		t.Error("somebody else's account went")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.accounts WHERE account_id = '`+mentioned+`'`); n != 0 {
		t.Error("the names of the account that was only mentioned are still there")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.erasures WHERE subject_key IS NULL AND subject_handle_sha256 IS NULL AND done_at IS NOT NULL
		AND (stats->>'other_ids')::int = 4 AND (stats->>'items')::int = 4 AND (stats->>'held_comments')::int = 1`); n != 1 {
		var stats string
		_ = s.DB.QueryRow(ctx, `SELECT stats::text FROM analysis.erasures`).Scan(&stats)
		t.Errorf("the request after it was applied: %s", stats)
	}

	// Answered only once every ID found is erased; an ID that comes later
	// with the handle and holds nothing here asks for no new answer.
	answer := func(want int) {
		t.Helper()
		settleErasure(t, s)
		got, err := s.AnswerErasures(ctx, 10)
		if err != nil || got[ErasureAnswerDone] != want {
			t.Fatalf("answers %v (%v), want %d done", got, err, want)
		}
	}
	answer(1)
	// Pages keep the name: one known, one whose own record comes, and then
	// a post of theirs.
	if n, err := s.UpsertAccountProfiles(ctx, []core.AccountProfile{{Account: core.Account{ID: "fb:account:8", Platform: "facebook",
		Handle: "some.one", DisplayName: "اسم"}, Version: 1}}); err != nil || n != 1 {
		t.Fatalf("%d profiles stored (%v)", n, err)
	}
	later := codeItem("later", "pfbidL", "Some.One", "تعليق جديد", at)
	later.Accounts = append(later.Accounts, core.Account{ID: mentioned, Platform: "facebook", Handle: "someone", DisplayName: "اسم"})
	ingest(later, codeItem("page2", "7", "some.one", "رد ثاني", at), codeItem("page3", "8", "some.one", "رد ثالث", at))
	want["later"], want["page2"], want["page3"] = "erased:r1", "7", "8"
	left(mentioned)
	if got := writers(t, s); !maps.Equal(got, want) {
		t.Fatalf("writers %v\nwant %v", got, want)
	}
	pending(1)
	apply(1)
	answer(0)
	left(append(mine, "fb:account:pfbidL")...)

	// The comment read while the collector erased, sent again under the
	// replacement as the same reading.
	again := codeItem("between", "erased:r1", "", "تعليق خامس", at)
	again.Accounts = nil
	ingest(again)
	want["between"] = "erased:r1"
	if got := writers(t, s); !maps.Equal(got, want) {
		t.Fatalf("writers %v\nwant %v", got, want)
	}
	if got, err := s.AnswerErasures(ctx, 10); err != nil || len(got) != 0 {
		t.Fatalf("answered %v (%v) while an ID waits", got, err)
	}
	pending(1)
	apply(1)
	left("fb:account:pfbidB")
	answer(1)
	if n := count(t, s, `SELECT count(*) FROM analysis.erasures WHERE (stats->>'other_ids')::int = 5 AND (stats->>'items')::int = 4 AND answers = 2`); n != 1 {
		t.Error("the counts of the second pass aren't added to the first's")
	}

	// Read again under a code nobody named, with a name and no handle, a
	// newer reading: the comment keeps the replacement, held or not, and
	// nothing of that reading's writer stays, nor the picture that came
	// before it.
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{{MediaID: "m2", OwnerContentID: "fb:account:pfbidN", Platform: "facebook",
		SourceID: "fb:account:7", Kind: "photo", Role: "profile_picture", Bucket: "b", Key: "k", AckFormat: "fb"}}, "analysis"); err != nil {
		t.Fatal(err)
	}
	unnamed := codeItem("subject", "pfbidN", "", "تعليق اول معدل", at)
	unnamed.Version, unnamed.ObservedAt = items[0].Version+1, time.Now()
	s.CommentShare = 1e-9
	ingest(unnamed, codeItem("held", "pfbidN2", "", "تعليق محجوز", at))
	s.CommentShare = 1
	if got := writers(t, s); !maps.Equal(got, want) {
		t.Fatalf("writers %v\nwant %v", got, want)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = 'fb:comment:subject' AND text = 'تعليق اول معدل'`); n != 1 {
		t.Error("the new reading's text isn't stored")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE item->>'AuthorID' = '`+erFBRep+`' AND item::text NOT LIKE '%pfbid%'`); n != 1 {
		t.Error("the held comment names a writer again")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.accounts WHERE account_id LIKE '%pfbidN%'`); n != 0 {
		t.Error("the reading's writer is named")
	}
	pending(1)
	apply(1)
	left("fb:account:pfbidN", "fb:account:pfbidN2")
	answer(1)

	// Later content of every ID, also without the handle, stays covered.
	for i, code := range []string{"pfbidS", "pfbidA", "pfbidNeverSeen", "pfbidH", "pfbidL", "pfbidB", "pfbidN", "pfbidN2", "4242"} {
		id := fmt.Sprintf("again%d", i)
		ingest(codeItem(id, code, "", "تعليق "+id, at))
		want[id] = "erased:r1"
	}
	if got := writers(t, s); !maps.Equal(got, want) {
		t.Fatalf("writers %v\nwant %v", got, want)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.erasure_ids`); n != 0 {
		t.Errorf("%d IDs still kept", n)
	}
	// Read again as the same record, it isn't kept again. Sent again as a
	// new record with one ID more, it waits (record mode), is applied again
	// and answered again; applied again after a restore, it changes nothing.
	if _, err := s.ErasePersonal(ctx, req, "analysis"); err != nil {
		t.Fatal(err)
	}
	pending(0)
	ingest(codeItem("more", "pfbidM", "", "تعليق سادس", at))
	req.EventID, req.SubjectAliases = "e2", append(req.SubjectAliases, "fb:account:pfbidM")
	if _, err := s.ErasePersonal(ctx, req, "analysis"); err != nil {
		t.Fatal(err)
	}
	pending(1)
	apply(1)
	answer(1)
	left("fb:account:pfbidM")
	want["more"] = "erased:r1"
	s.ErasureMode = config.ErasureApply
	if _, err := s.ErasePersonal(ctx, req, "analysis"); err != nil {
		t.Fatal(err)
	}
	if got := writers(t, s); !maps.Equal(got, want) {
		t.Fatalf("writers %v\nwant %v", got, want)
	}
	pending(0)
	answer(1)
}

// TestHandleHash: the hash of a handle worked out in SQL is the contract's.
func TestHandleHash(t *testing.T) {
	s := testStore(t)
	for _, handle := range []string{"Ahmad.Demo.7", "ahmaddemo7", "SOME.one", "x", "...", ""} {
		var got string
		if err := s.DB.QueryRow(context.Background(), `SELECT coalesce(`+handleHash("$1::text")+`, '')`, handle).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := contracts.FacebookHandleSHA256(handle); got != want {
			t.Errorf("%q: %q, want %q", handle, got, want)
		}
	}
}

// settleErasure stands in for the jobs an erasure's answer waits for.
func settleErasure(t *testing.T, s *Store) {
	t.Helper()
	for _, table := range []string{"erasure_waits", "face_crop_deletes", "outbox"} {
		if _, err := s.DB.Exec(context.Background(), `DELETE FROM analysis.`+table); err != nil {
			t.Fatal(err)
		}
	}
}

// TestEraseBeforeTheRequest: content can come back under a replacement
// before the request is read; its former code waits for the request.
func TestEraseBeforeTheRequest(t *testing.T) {
	s := facesStore(t)
	s.ErasureKey, s.ErasureMode = []byte(strings.Repeat("k", 32)), config.ErasureApply
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	again := codeItem("1", "erased:r1", "", "نص التعليق", at)
	again.Accounts = nil
	for _, it := range []*core.Item{codeItem("1", "pfbidB", "", "نص التعليق", at), codeItem("2", "pfbidB", "", "نص اخر", at), again} {
		if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.PendingErasures(ctx); err != nil || n != 1 {
		t.Fatalf("%d erasures wait (%v), want 1", n, err)
	}
	if n, err := s.ApplyPendingErasures(ctx, 10, "analysis"); err != nil || n != 0 {
		t.Fatalf("%d applied without a request (%v)", n, err)
	}
	if _, err := s.ErasePersonal(ctx, fbErasure("pfbidS", ""), "analysis"); err != nil {
		t.Fatal(err)
	}
	if got := writers(t, s); got["1"] != "erased:r1" || got["2"] != "erased:r1" {
		t.Fatalf("writers %v", got)
	}
	if n, err := s.PendingErasures(ctx); err != nil || n != 0 {
		t.Fatalf("%d erasures wait (%v), want 0", n, err)
	}
}

// TestEraseRefusesACommonHandle: a handle that more accounts have than one
// person can isn't theirs alone: the request is refused, nothing is erased,
// and none of its IDs is kept.
func TestEraseRefusesACommonHandle(t *testing.T) {
	s := facesStore(t)
	s.ErasureKey, s.ErasureMode = []byte(strings.Repeat("k", 32)), config.ErasureApply
	ctx := context.Background()
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.comment_holds (content_id, created_at, platform, post_id, source_id, author_key, version, observed_at, item)
		SELECT 'fb:comment:' || n, now(), 'facebook', 'fb:post:1', 'fb:account:7', convert_to('fb:account:pfbid' || n, 'UTF8'), 1, now(),
			jsonb_build_object('AuthorID', 'fb:account:pfbid' || n, 'Accounts', jsonb_build_array(jsonb_build_object('ID', 'fb:account:pfbid' || n, 'Handle', 'People')))
		FROM generate_series(1, $1::int) n`, maxHandleIDs+1); err != nil {
		t.Fatal(err)
	}
	stats, err := s.ErasePersonal(ctx, fbErasure("pfbid1", "people", "fb:account:pfbid2"), "analysis")
	if err != nil || stats["refused"] != 1 {
		t.Fatalf("%v (%v), want it refused", stats, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE item->>'AuthorID' LIKE 'fb:account:pfbid%'`); n != maxHandleIDs+1 {
		t.Fatalf("%d writers left", n)
	}
	if n := count(t, s, `SELECT (SELECT count(*) FROM analysis.erasure_ids) + (SELECT count(*) FROM analysis.erasure_suppressions)
		+ (SELECT count(*) FROM analysis.erasures WHERE refusal <> 'invalid' OR subject_key IS NOT NULL OR subject_handle_sha256 IS NOT NULL)`); n != 0 {
		t.Fatal("something of the refused request was kept")
	}
}

// TestAccountColumns: heldIDs looks in every column that can hold an
// account's ID. A new one belongs in accountColumns, or here with the reason
// it needs no look.
func TestAccountColumns(t *testing.T) {
	s := facesStore(t)
	elsewhere := []string{
		"analyses.source_id",                // of an item found by content_items
		"candidate_scores.account_id",       // goes with its candidate
		"content_items.author_id",           // the same as author_key
		"erasure_ids.account_id",            // the IDs themselves
		"location_publish_queue.account_id", // goes with the job's next round
	}
	var known []string
	for _, c := range accountColumns {
		known = append(known, c.table+"."+c.column)
	}
	rows, err := s.DB.Query(context.Background(), `SELECT c.relname || '.' || a.attname FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'analysis'
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition AND a.atttypid IN ('text'::regtype, 'bytea'::regtype)
			AND (a.attname LIKE '%account_id' OR a.attname IN ('author_id', 'author_key', 'source_id', 'owner_content_id'))`)
	if err != nil {
		t.Fatal(err)
	}
	columns, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range columns {
		if !slices.Contains(known, c) && !slices.Contains(elsewhere, c) {
			t.Errorf("%s isn't in accountColumns", c)
		}
	}
	for _, c := range append(known, elsewhere...) {
		if !slices.Contains(columns, c) {
			t.Errorf("there is no %s", c)
		}
	}
}
