package store

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

type mixPub struct {
	key string
	msg *analysisv1.AudienceMix // nil: a tombstone
}

// runAudienceMix runs every step of the window before now's Iraq day and
// takes what it wrote, each record checked against the contract
// (production mode).
func runAudienceMix(t *testing.T, s *Store, now time.Time) (AudienceMixStats, map[string]mixPub) {
	t.Helper()
	ctx := context.Background()
	var sum AudienceMixStats
	for i := 0; ; i++ {
		st, err := s.AudienceMixStep(ctx, now, 30, 2)
		if err != nil {
			t.Fatal(err)
		}
		if st.Busy || i > 20 {
			t.Fatalf("step %d: %+v", i, st)
		}
		sum.Accounts += st.Accounts
		sum.Records += st.Records
		sum.Unchanged += st.Unchanged
		sum.Tombstones += st.Tombstones
		sum.Skipped += st.Skipped
		if st.Finished {
			break
		}
	}
	rows, err := s.DB.Query(ctx, `DELETE FROM analysis.outbox WHERE topic = $1 RETURNING key, type, payload`, topics.AnalysisAudienceMix)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]mixPub{}
	for rows.Next() {
		var key, typ string
		var payload []byte
		if err := rows.Scan(&key, &typ, &payload); err != nil {
			t.Fatal(err)
		}
		if typ != "securebrand.analysis.v1.AudienceMix" {
			t.Errorf("%s: type %q", key, typ)
		}
		p := mixPub{key: key}
		if payload != nil {
			p.msg = &analysisv1.AudienceMix{}
			mustUnmarshal(t, payload, p.msg)
			if err := conformance.AudienceMix(p.msg, conformance.Options{Production: true}); err != nil {
				t.Errorf("%s: conformance: %v", key, err)
			}
		}
		if _, dup := out[key]; dup {
			t.Errorf("%s written twice", key)
		}
		out[key] = p
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sum.Finished = true
	return sum, out
}

func shares(ss []*analysisv1.AudienceShare) map[string]int64 {
	m := map[string]int64{}
	for _, s := range ss {
		m[s.GetValue()] = s.GetCommenters()
	}
	return m
}

// TestAudienceMix: each account's commenters in the window, by stated
// country and by main language; values under 5 commenters in "other"; a
// record the same as the day before isn't sent again; an account without
// comments in the window, or erased, is withdrawn; an ID that isn't an
// account is skipped.
func TestAudienceMix(t *testing.T) {
	s := testStore(t)
	s.AudienceEdges, s.AudienceKeepDays = true, 60
	s.CommentShare = 1 // all stored, so the AI's readings can be written
	ctx := context.Background()
	now := time.Now()
	n := now.In(s.Loc)
	at := time.Date(n.Year(), n.Month(), n.Day(), 12, 0, 0, 0, s.Loc).AddDate(0, 0, -1) // yesterday, in the window
	firstDay := at.AddDate(0, 0, -29)                                                   // the window's first day
	const page, small, gone, sound = "tt:account:9", "tt:account:8", "tt:account:7", "tt:sound:3"
	var items []*core.Item
	add := func(id, owner, author string, when time.Time) *core.Item {
		it := audienceComment(id, owner, author, when)
		items = append(items, it)
		return it
	}
	first := add("tt:comment:1a", page, "tt:account:1", at)
	first.Accounts = []core.Account{{ID: page, Platform: "tiktok", Handle: "page9", DisplayName: "Page Nine"}}
	add("tt:comment:1b", page, "tt:account:1", at)
	for _, c := range []string{"2", "3", "4", "5", "6", "7", "10", "11", "12"} {
		add("tt:comment:"+c, page, "tt:account:"+c, at)
	}
	add("tt:comment:old", page, "tt:account:2", at.AddDate(0, 0, -40)) // kept, but before the window
	add("tt:comment:today", page, "tt:account:3", now)                 // after the window
	add("tt:comment:s1", small, "tt:account:1", at)
	add("tt:comment:g1", gone, "tt:account:2", firstDay)
	add("tt:comment:x1", sound, "tt:account:2", at)
	if _, err := s.Ingest(ctx, items, plan); err != nil {
		t.Fatal(err)
	}
	// Stated locations: seven in Iraq, two in Saudi Arabia; an estimated
	// one doesn't count yet.
	for c, country := range map[string]string{"1": "IQ", "2": "IQ", "3": "IQ", "4": "IQ", "5": "IQ", "6": "IQ", "7": "IQ", "10": "SA", "11": "SA"} {
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.account_locations (account_id, platform, basis, country, confidence, signals, computed_at)
			VALUES ($1, 'tt', 1, $2, 0.9, '[]', now())`, "tt:account:"+c, country); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.account_locations (account_id, platform, basis, country, confidence, signals, computed_at)
		VALUES ('tt:account:12', 'tt', 2, 'KW', 0.5, '[]', now())`); err != nil {
		t.Fatal(err)
	}
	// What the AI read: five write in Iraqi Arabic, one in English (fewer
	// than 5: other). Account 1's comment on the small page counts for it
	// too.
	byID := map[string]*core.Item{}
	for _, it := range items {
		byID[it.ContentID] = it
	}
	for id, r := range map[string]core.Result{
		"tt:comment:1a": {Lang: "ar", Dialect: "iraqi"}, "tt:comment:s1": {Lang: "ar", Dialect: "iraqi"},
		"tt:comment:2": {Lang: "ar", Dialect: "iraqi"}, "tt:comment:3": {Lang: "ar", Dialect: "iraqi"},
		"tt:comment:4": {Lang: "ar", Dialect: "iraqi"}, "tt:comment:5": {Lang: "ar", Dialect: "iraqi"},
		"tt:comment:6": {Lang: "en", Dialect: "none"},
	} {
		write(t, s, byID[id], r)
	}

	if due, err := s.AudienceMixDue(ctx, now, 0); err != nil || !due {
		t.Fatalf("due %v %v, want due", due, err)
	}
	if due, err := s.AudienceMixDue(ctx, time.Date(n.Year(), n.Month(), n.Day(), 0, 10, 0, 0, s.Loc), 30*time.Minute); err != nil || due {
		t.Fatalf("due at 00:10 with 30 minutes to wait: %v %v", due, err)
	}
	st, got := runAudienceMix(t, s, now)
	if st.Accounts != 4 || st.Records != 3 || st.Skipped != 1 || st.Unchanged != 0 || st.Tombstones != 0 {
		t.Fatalf("first run %+v", st)
	}
	m := got[page].msg
	if m == nil {
		t.Fatalf("no record for the page: %v", got)
	}
	if m.GetEventId() != fmt.Sprintf("%s:%d", page, now.Unix()/60) || m.GetPlatform() != "tt" || m.GetWindowDays() != 30 || m.GetComments() != 11 || m.GetCommenters() != 10 ||
		m.GetCommentersLocated() != 9 || m.GetCommentersWithLanguage() != 6 || m.GetAccountHandle() != "page9" || m.GetAccountName() != "Page Nine" {
		t.Fatalf("page's record %v", m)
	}
	if end := m.GetWindowEnd().AsTime().In(s.Loc); end.Hour() != 0 || end.Format(time.DateOnly) != n.Format(time.DateOnly) {
		t.Fatalf("window_end %v, want the start of today", end)
	}
	if c := shares(m.GetCountries()); len(c) != 2 || c["IQ"] != 7 || c["other"] != 2 || m.GetCountries()[0].GetValue() != "IQ" ||
		m.GetCountries()[1].GetValue() != "other" {
		t.Fatalf("countries %v", m.GetCountries())
	}
	if sh := m.GetCountries()[0].GetShare(); sh < 0.777 || sh > 0.778 {
		t.Fatalf("Iraq's share %v, want 7/9", sh)
	}
	if l := shares(m.GetLanguages()); len(l) != 2 || l["iraqi"] != 5 || l["other"] != 1 {
		t.Fatalf("languages %v", m.GetLanguages())
	}
	if sm := got[small].msg; sm == nil || sm.GetCommenters() != 1 || shares(sm.GetCountries())["other"] != 1 || len(sm.GetCountries()) != 1 {
		t.Fatalf("small page's record %v", got[small])
	}
	if got[gone].msg == nil || got[sound].key != "" {
		t.Fatalf("the window's first day counts; a sound isn't an account: %v", got)
	}
	if due, err := s.AudienceMixDue(ctx, now, 0); err != nil || due {
		t.Fatalf("due again after the run: %v %v", due, err)
	}
	if st, err := s.AudienceMixStep(ctx, now, 30, 2); err != nil || !st.Finished || st.Records != 0 {
		t.Fatalf("a step after the run: %+v %v", st, err)
	}

	// The next day: today's comment joins the page's window, the small page
	// is unchanged, and the first day's comment has left the window.
	st, got = runAudienceMix(t, s, now.Add(24*time.Hour))
	if st.Accounts != 3 || st.Records != 1 || st.Unchanged != 1 || st.Tombstones != 1 || st.Skipped != 1 {
		t.Fatalf("next day %+v %v", st, got)
	}
	if m := got[page].msg; m == nil || m.GetEventId() != fmt.Sprintf("%s:%d", page, now.Add(24*time.Hour).Unix()/60) || m.GetComments() != 12 || m.GetCommenters() != 10 {
		t.Fatalf("page's next record %v", got[page])
	}
	if p, ok := got[gone]; !ok || p.msg != nil {
		t.Fatalf("no tombstone for the page without comments: %v", got)
	}

	// Erasure: the page's record is withdrawn at once and forgotten; the
	// page already withdrawn gets no second tombstone.
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		for id, want := range map[string]bool{page: true, gone: false} {
			sent, err := eraseAudienceMix(ctx, tx, id)
			if err != nil {
				return err
			}
			if sent != want {
				t.Errorf("%s: tombstone %v, want %v", id, sent, want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.outbox WHERE topic = $1 AND key = $2 AND payload IS NULL`, topics.AnalysisAudienceMix, page); n != 1 {
		t.Fatalf("%d tombstones for the erased page, want 1", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.audience_mix_published WHERE account_id IN ($1, $2)`, page, gone); n != 0 {
		t.Fatalf("%d published rows kept for erased accounts", n)
	}
}

// TestAudienceShares: values under 5 commenters and "other" go in "other",
// last; the rest the most first, then by value.
func TestAudienceShares(t *testing.T) {
	got := audienceShares([]audienceCount{{"SA", 5}, {"IQ", 9}, {"TR", 4}, {"other", 1}, {"JO", 5}}, 24)
	want := []string{"IQ:9", "JO:5", "SA:5", "other:5"}
	if len(got) != len(want) {
		t.Fatalf("shares %v", got)
	}
	var sum float64
	for i, s := range got {
		if v := s.GetValue() + ":" + strconv.FormatInt(s.GetCommenters(), 10); v != want[i] {
			t.Errorf("share %d: %s, want %s", i, v, want[i])
		}
		sum += float64(s.GetShare())
	}
	if sum < 0.999 || sum > 1.001 {
		t.Fatalf("shares add up to %v", sum)
	}
	if audienceShares(nil, 0) != nil {
		t.Fatal("shares of none")
	}
}
