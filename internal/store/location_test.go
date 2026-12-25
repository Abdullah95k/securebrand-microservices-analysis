package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

const (
	kStatedCountry  = analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_STATED_COUNTRY
	kStatedLocation = analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_STATED_LOCATION
	kName           = analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_NAME
	kBio            = analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_BIO
	basisStated     = analysisv1.LocationBasis_LOCATION_BASIS_STATED
	basisUnknown    = analysisv1.LocationBasis_LOCATION_BASIS_UNKNOWN
)

var (
	basra   = []location.Observation{{Kind: kStatedCountry, Country: "IQ"}, {Kind: kStatedLocation, Country: "IQ", Subdivision: "IQ-BA", City: "Basra"}}
	jordan  = []location.Observation{{Kind: kBio, Country: "JO"}}
	iqName  = []location.Observation{{Kind: kName, Country: "IQ"}}
	iqFlag  = []location.Observation{{Kind: kName, Country: "IQ", FlagLike: true}}
	egyName = []location.Observation{{Kind: kName, Country: "EG"}}
)

// locPub is a record taken from the outbox (nil: a tombstone).
type locPub struct {
	key string
	msg *analysisv1.AccountLocation
}

// takeLocations runs the publish job and takes what it wrote, each record
// checked against the contract (production mode).
func takeLocations(t *testing.T, s *Store, public bool) (LocationPublishStats, []locPub) {
	t.Helper()
	ctx := context.Background()
	st, err := s.PublishLocations(ctx, 1000, public)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB.Query(ctx, `DELETE FROM analysis.outbox WHERE topic = $1 RETURNING id, key, type, payload`, topics.AnalysisAccountLocation)
	if err != nil {
		t.Fatal(err)
	}
	type rec struct {
		id      int64
		key     string
		typ     string
		payload []byte
	}
	var recs []rec
	for rows.Next() {
		var r rec
		if err := rows.Scan(&r.id, &r.key, &r.typ, &r.payload); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, r)
	}
	rows.Close()
	var out []locPub
	for _, r := range recs {
		if r.typ != "securebrand.analysis.v1.AccountLocation" {
			t.Errorf("%s: type %q", r.key, r.typ)
		}
		p := locPub{key: r.key}
		if r.payload != nil {
			p.msg = &analysisv1.AccountLocation{}
			mustUnmarshal(t, r.payload, p.msg)
			if err := conformance.AccountLocation(p.msg, conformance.Options{Production: true}); err != nil {
				t.Errorf("%s: conformance: %v", r.key, err)
			}
			if p.msg.GetAccountId() != r.key {
				t.Errorf("key %q, record %q", r.key, p.msg.GetAccountId())
			}
		}
		out = append(out, p)
	}
	return st, out
}

func decide(t *testing.T, s *Store) LocationDecideStats {
	t.Helper()
	st, err := s.DecideLocations(context.Background(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func upsertRecords(t *testing.T, s *Store, recs ...core.LocationRecord) int {
	t.Helper()
	n, err := s.UpsertLocationRecords(context.Background(), recs)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func writeNames(t *testing.T, s *Store, names map[string][]location.Observation) {
	t.Helper()
	ctx := context.Background()
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b := &pgx.Batch{}
		queueLocationNames(b, names)
		return tx.SendBatch(ctx, b).Close()
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestLocationRecords: the latest record wins, a partial one only fills an
// account with nothing from a record, a record that states nothing clears
// what an earlier one did, and only a change waits for the decision job.
func TestLocationRecords(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const a, b = "tt:account:1", "tt:account:2"
	if n := upsertRecords(t, s, core.LocationRecord{AccountID: a, Version: 2, Observations: basra},
		core.LocationRecord{AccountID: a, Version: 1, Observations: jordan}); n != 1 {
		t.Fatalf("written %d", n)
	}
	waiting := func() int64 {
		n, err := s.LocationDecideBacklog(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := waiting(); n != 1 {
		t.Fatalf("waiting %d", n)
	}
	// Older, then partial: neither replaces the record.
	upsertRecords(t, s, core.LocationRecord{AccountID: a, Version: 1, Observations: jordan})
	upsertRecords(t, s, core.LocationRecord{AccountID: a, Version: 3, Partial: true, Observations: jordan})
	// A partial record fills an account with nothing yet.
	upsertRecords(t, s, core.LocationRecord{AccountID: b, Version: 1, Partial: true, Observations: jordan})
	if st := decide(t, s); st.Decided != 2 || st.Known != 2 || st.Changed != 2 {
		t.Fatalf("decided %+v", st)
	}
	var country, sub, city string
	var basis int16
	if err := s.DB.QueryRow(ctx, `SELECT basis, country, subdivision, city FROM analysis.account_locations WHERE account_id = $1`, a).
		Scan(&basis, &country, &sub, &city); err != nil {
		t.Fatal(err)
	}
	if basis != int16(basisStated) || country != "IQ" || sub != "IQ-BA" || city != "Basra" {
		t.Errorf("a: %d %s %s %s", basis, country, sub, city)
	}
	if err := s.DB.QueryRow(ctx, `SELECT country FROM analysis.account_locations WHERE account_id = $1`, b).Scan(&country); err != nil || country != "JO" {
		t.Errorf("b: %q %v", country, err)
	}
	// The same record again: nothing to decide.
	upsertRecords(t, s, core.LocationRecord{AccountID: a, Version: 4, Observations: basra})
	if n := waiting(); n != 0 {
		t.Errorf("unchanged record: waiting %d", n)
	}
	// A record that states nothing now: the location is lost, kept as
	// unknown.
	upsertRecords(t, s, core.LocationRecord{AccountID: a, Version: 5})
	if st := decide(t, s); st.Decided != 1 || st.Known != 0 || st.Changed != 1 {
		t.Fatalf("cleared: %+v", st)
	}
	var nullCountry *string
	if err := s.DB.QueryRow(ctx, `SELECT basis, country FROM analysis.account_locations WHERE account_id = $1`, a).Scan(&basis, &nullCountry); err != nil ||
		basis != int16(basisUnknown) || nullCountry != nil {
		t.Errorf("cleared: basis %d country %v err %v", basis, nullCountry, err)
	}
	// Unknown again: nothing changes.
	upsertRecords(t, s, core.LocationRecord{AccountID: a, Version: 6, Observations: []location.Observation{{Kind: kName, Country: "IQ", FlagLike: true},
		{Kind: kName, Country: "JO", FlagLike: true}}})
	if st := decide(t, s); st.Decided != 1 || st.Known != 0 || st.Changed != 0 {
		t.Errorf("a tie stays unknown: %+v", st)
	}
	// A partial record older than the one that cleared it fills nothing.
	upsertRecords(t, s, core.LocationRecord{AccountID: a, Version: 5, Partial: true, Observations: jordan})
	if n := waiting(); n != 0 {
		t.Errorf("an older partial record filled a cleared one: waiting %d", n)
	}
	// A record stating nothing for an account never seen: kept as having a
	// record of its own, nothing to decide.
	upsertRecords(t, s, core.LocationRecord{AccountID: "tt:account:3", Version: 1})
	var own bool
	if err := s.DB.QueryRow(ctx, `SELECT own_record FROM analysis.location_inputs WHERE account_id = 'tt:account:3' AND decide_after IS NULL`).
		Scan(&own); err != nil || !own {
		t.Errorf("empty record: own %v err %v", own, err)
	}
}

// TestLocationPublish: a known location goes out once, with the account's
// names, and again only when it changes; unknown goes out only after a
// known one did; an ID that isn't an account never goes out.
func TestLocationPublish(t *testing.T) {
	s := testStore(t)
	started := int(time.Now().Unix() / 60)
	ctx := context.Background()
	const a, n, g = "tt:account:1", "tt:account:2", "fb:group:9"
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.accounts (account_id, platform, handle, display_name) VALUES ($1, 'tiktok', 'page.one', 'Page One')`, a); err != nil {
		t.Fatal(err)
	}
	upsertRecords(t, s, core.LocationRecord{AccountID: a, Version: 1, Observations: basra})
	writeNames(t, s, map[string][]location.Observation{n: iqFlag, g: iqName, "tt:account:4": nil})
	if st := decide(t, s); st.Decided != 3 || st.Known != 3 {
		t.Fatalf("decided %+v", st)
	}
	st, pubs := takeLocations(t, s, false)
	if st.Records != 2 || st.Skipped != 1 || st.Tombstones != 0 || len(pubs) != 2 {
		t.Fatalf("published %+v: %v", st, pubs)
	}
	got := map[string]*analysisv1.AccountLocation{}
	for _, p := range pubs {
		got[p.key] = p.msg
	}
	m := got[a]
	if m.GetBasis() != basisStated || m.GetCountryCode() != "IQ" || m.GetSubdivisionCode() != "IQ-BA" || m.GetCity() != "Basra" ||
		m.GetPlatform() != "tt" || m.GetAccountHandle() != "page.one" || m.GetAccountName() != "Page One" || m.GetConfidence() < 0.9 ||
		m.GetProvenance().GetPurpose() != "current" || m.GetEventId() == "" || m.GetComputedAt() == nil || len(m.GetSignals()) != 2 {
		t.Errorf("a: %v", m)
	}
	if m := got[n]; m.GetCountryCode() != "IQ" || m.GetCity() != "" || len(m.GetSignals()) != 1 || m.GetSignals()[0].GetKind() != kName {
		t.Errorf("name only: %v", m)
	}
	// Nothing changed: nothing more.
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.location_publish_queue (account_id) VALUES ($1)`, a); err != nil {
		t.Fatal(err)
	}
	if st, pubs := takeLocations(t, s, false); st.Unchanged != 1 || len(pubs) != 0 {
		t.Errorf("again: %+v %v", st, pubs)
	}
	// The account's name changes (D-092): its record goes out again.
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.accounts SET display_name = 'Page One (new)' WHERE account_id = $1`, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.accounts SET url = 'https://example.invalid/p' WHERE account_id = $1`, a); err != nil {
		t.Fatal(err)
	}
	if st, pubs := takeLocations(t, s, false); st.Read != 1 || st.Records != 1 || len(pubs) != 1 || pubs[0].msg.GetAccountName() != "Page One (new)" {
		t.Errorf("renamed: %+v %v", st, pubs)
	}
	// The name changes: the record changes and goes out again.
	writeNames(t, s, map[string][]location.Observation{n: egyName})
	decide(t, s)
	if st, pubs := takeLocations(t, s, false); st.Records != 1 || len(pubs) != 1 || pubs[0].msg.GetCountryCode() != "EG" {
		t.Errorf("changed: %+v %v", st, pubs)
	}
	// The name states nothing now: unknown goes out, as one went before.
	writeNames(t, s, map[string][]location.Observation{n: nil})
	decide(t, s)
	st, pubs = takeLocations(t, s, false)
	if st.Records != 1 || len(pubs) != 1 || pubs[0].msg.GetBasis() != basisUnknown || pubs[0].msg.GetCountryCode() != "" {
		t.Errorf("lost: %+v %v", st, pubs)
	}
	var version int
	if err := s.DB.QueryRow(ctx, `SELECT version FROM analysis.location_published WHERE account_id = $1`, n).Scan(&version); err != nil || version < started+2 {
		t.Errorf("version %d %v", version, err)
	}
}

// TestLocationPublishPublic: with publish "public", only accounts with a
// record of their own go out; one known only by its name is withdrawn,
// and goes out once a record of its own arrives, even one stating nothing.
func TestLocationPublishPublic(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const a, n = "tt:account:1", "tt:account:2"
	upsertRecords(t, s, core.LocationRecord{AccountID: a, Version: 1, Observations: basra})
	writeNames(t, s, map[string][]location.Observation{n: iqName})
	decide(t, s)
	// First published under "all".
	if st, _ := takeLocations(t, s, false); st.Records != 2 {
		t.Fatalf("all: %+v", st)
	}
	var sent int
	if err := s.DB.QueryRow(ctx, `SELECT version FROM analysis.location_published WHERE account_id = $1`, n).Scan(&sent); err != nil {
		t.Fatal(err)
	}
	// Changed under "public": the name-only account is withdrawn.
	writeNames(t, s, map[string][]location.Observation{n: egyName})
	decide(t, s)
	st, pubs := takeLocations(t, s, true)
	if st.Tombstones != 1 || len(pubs) != 1 || pubs[0].key != n || pubs[0].msg != nil {
		t.Fatalf("public: %+v %v", st, pubs)
	}
	// Its version stays, so no event ID is used twice.
	var version int
	if err := s.DB.QueryRow(ctx, `SELECT version FROM analysis.location_published WHERE account_id = $1 AND hash IS NULL`, n).
		Scan(&version); err != nil || version != sent {
		t.Errorf("withdrawn: version %d %v", version, err)
	}
	// Its own record arrives, stating nothing: it goes out now.
	upsertRecords(t, s, core.LocationRecord{AccountID: n, Version: 1})
	if st, pubs := takeLocations(t, s, true); st.Records != 1 || len(pubs) != 1 || pubs[0].msg.GetCountryCode() != "EG" ||
		int(pubs[0].msg.GetProvenance().GetAnalysisVersion()) <= sent ||
		pubs[0].msg.GetEventId() != fmt.Sprintf("%s:%d", n, pubs[0].msg.GetProvenance().GetAnalysisVersion()) {
		t.Errorf("own record: %+v %v", st, pubs)
	}
}

// TestLocationNamesAtIngest: every visible item's author's display name is
// kept, a comment not read included; a name stating nothing clears an
// earlier one; an erased author's (its replacement ID) never.
func TestLocationNamesAtIngest(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)
	item := func(id, author string, obs []location.Observation) *core.Item {
		return &core.Item{ContentID: id, Platform: "tiktok", Kind: core.KindComment, SourceID: "tt:account:9", ThreadID: "tt:post:1",
			ParentID: "tt:post:1", AuthorID: author, AuthorKey: []byte(author), CreatedAt: at, ObservedAt: at, Text: "حلو " + id,
			Status: core.StatusVisible, Version: 1, AuthorNameRead: true, AuthorLocation: obs}
	}
	s.CommentShare = 1e-9 // none in the sample
	items := []*core.Item{
		item("tt:comment:1", "tt:account:1", iqName),
		item("tt:comment:2", "tt:account:erased:r1", iqName),
		item("tt:comment:3", "tt:account:3", nil),
	}
	st, err := s.Ingest(ctx, items, plan)
	if err != nil {
		t.Fatal(err)
	}
	if st.NotSampled != 3 {
		t.Fatalf("not sampled %d", st.NotSampled)
	}
	names := func() map[string]bool {
		rows, err := s.DB.Query(ctx, `SELECT account_id FROM analysis.location_inputs WHERE name IS NOT NULL`)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, id := range ids {
			out[id] = true
		}
		return out
	}
	if got := names(); len(got) != 1 || !got["tt:account:1"] {
		t.Fatalf("names %v", got)
	}
	// The author's name states nothing now.
	again := item("tt:comment:4", "tt:account:1", nil)
	if _, err := s.Ingest(ctx, []*core.Item{again}, plan); err != nil {
		t.Fatal(err)
	}
	if got := names(); len(got) != 0 {
		t.Errorf("cleared: %v", got)
	}
}

// TestLocationErasure: an erased account's observations and location go,
// a tombstone follows the record that went out, and later records of it
// are not stored.
func TestLocationErasure(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const a, other = "tt:account:1", "tt:account:2"
	upsertRecords(t, s, core.LocationRecord{AccountID: a, Version: 1, Observations: basra},
		core.LocationRecord{AccountID: other, Version: 1, Observations: basra})
	decide(t, s)
	takeLocations(t, s, false)
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		n, err := eraseLocation(ctx, tx, a)
		if n != 2 {
			t.Errorf("deleted %d", n)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	st, pubs := takeLocations(t, s, false)
	if st.Tombstones != 1 || len(pubs) != 1 || pubs[0].key != a || pubs[0].msg != nil {
		t.Fatalf("erased: %+v %v", st, pubs)
	}
	var left int
	if err := s.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.location_inputs WHERE account_id = $1) +
		(SELECT count(*) FROM analysis.account_locations WHERE account_id = $1) +
		(SELECT count(*) FROM analysis.location_published WHERE account_id = $1)`, a).Scan(&left); err != nil || left != 0 {
		t.Errorf("left %d %v", left, err)
	}
	// Its records are suppressed from now on (D-098).
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.erasure_suppressions (subject_hash, replacement_id, request_id) VALUES ($1, 'tt:account:erased:r1', 'r1')`,
		s.SubjectHash(a)); err != nil {
		t.Fatal(err)
	}
	if n := upsertRecords(t, s, core.LocationRecord{AccountID: a, Version: 2, Observations: basra}); n != 0 {
		t.Errorf("suppressed record written: %d", n)
	}
}

func TestAccountKind(t *testing.T) {
	for id, want := range map[string]bool{"fb:account:1": true, "tt:account:erased:r1": true, "fb:page:1": false, "fb:account:": false,
		"account:1": false, "": false} {
		if got := accountKind(id); got != want {
			t.Errorf("accountKind(%q) = %v", id, got)
		}
	}
}
