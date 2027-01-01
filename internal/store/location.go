package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// Where accounts are from (owner D-101, docs/master/location-plan.md): each
// account's stated observations (from its own record and from its display
// name at ingest), the decision, and analysis.account_location.v1
// (compacted, keyed by the account ID). Observations carry a kind, a
// country, a governorate, a city and whether they are flag-like, never the
// text they came from.

// obsJSON is an observation as stored.
type obsJSON struct {
	K int32  `json:"k"`
	C string `json:"c"`
	S string `json:"s,omitempty"`
	T string `json:"t,omitempty"`
	F bool   `json:"f,omitempty"`
}

// encodeObs stores observations sorted, so an unchanged set compares equal;
// nil when there are none.
func encodeObs(obs []location.Observation) []byte {
	if len(obs) == 0 {
		return nil
	}
	js := make([]obsJSON, 0, len(obs))
	for _, o := range obs {
		js = append(js, obsJSON{K: int32(o.Kind), C: o.Country, S: o.Subdivision, T: o.City, F: o.FlagLike})
	}
	slices.SortFunc(js, func(a, b obsJSON) int {
		return strings.Compare(obsKey(a), obsKey(b))
	})
	b, _ := json.Marshal(js) // plain strings and numbers: cannot fail
	return b
}

func obsKey(o obsJSON) string {
	f := "0"
	if o.F {
		f = "1"
	}
	return strings.Join([]string{strconv.Itoa(int(o.K)), o.C, o.S, o.T, f}, "\x00")
}

func decodeObs(b []byte) ([]location.Observation, error) {
	if len(b) == 0 {
		return nil, nil
	}
	var js []obsJSON
	if err := json.Unmarshal(b, &js); err != nil {
		return nil, err
	}
	obs := make([]location.Observation, 0, len(js))
	for _, o := range js {
		obs = append(obs, location.Observation{Kind: analysisv1.LocationSignalKind(o.K), Country: o.C, Subdivision: o.S,
			City: o.T, FlagLike: o.F})
	}
	return obs, nil
}

// UpsertLocationRecords stores what accounts' own records state about where
// they are, the latest record winning (envelope.version). A partial record
// only fills an account with nothing stored from a record. A change queues
// the account for the decision job. An erased account's are never stored
// (D-098). It returns how many accounts were written.
func (s *Store) UpsertLocationRecords(ctx context.Context, recs []core.LocationRecord) (int, error) {
	latest := map[string]core.LocationRecord{}
	for _, r := range recs {
		if old, ok := latest[r.AccountID]; !ok || r.Version >= old.Version {
			latest[r.AccountID] = r
		}
	}
	ids := make([]string, 0, len(latest))
	for id := range latest {
		ids = append(ids, id)
	}
	sort.Strings(ids) // two batches lock the same accounts in one order
	written := 0
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sup, err := s.suppressions(ctx, tx, ids)
		if err != nil {
			return err
		}
		b := &pgx.Batch{}
		var counted []bool // whether each queued statement counts as written
		for _, id := range ids {
			if _, erased := sup[id]; erased {
				s.countReplaced("locations", 1)
				continue
			}
			r := latest[id]
			obs := encodeObs(r.Observations)
			// An account known so far only by its name now has a record of
			// its own: in public mode its location may go out now.
			b.Queue(`INSERT INTO analysis.location_publish_queue (account_id)
				SELECT i.account_id FROM analysis.location_inputs i JOIN analysis.account_locations l USING (account_id)
				WHERE i.account_id = $1 AND NOT i.own_record`, id)
			counted = append(counted, false)
			counted = append(counted, true)
			switch {
			case r.Partial && obs == nil:
				b.Queue(`INSERT INTO analysis.location_inputs (account_id, platform, own_record) VALUES ($1, $2, true)
					ON CONFLICT (account_id) DO UPDATE SET own_record = true, updated_at = now()
					WHERE NOT analysis.location_inputs.own_record`, id, core.PlatformCode(id))
			case r.Partial:
				b.Queue(`INSERT INTO analysis.location_inputs (account_id, platform, record, record_version, own_record, decide_after)
					VALUES ($1, $2, $3, $4, true, now())
					ON CONFLICT (account_id) DO UPDATE SET record = EXCLUDED.record, record_version = EXCLUDED.record_version,
						own_record = true, updated_at = now(), decide_after = coalesce(analysis.location_inputs.decide_after, now())
					WHERE analysis.location_inputs.record IS NULL AND (analysis.location_inputs.record_version IS NULL
						OR EXCLUDED.record_version > analysis.location_inputs.record_version)`, id, core.PlatformCode(id), obs, r.Version)
			case obs != nil:
				b.Queue(`INSERT INTO analysis.location_inputs (account_id, platform, record, record_version, own_record, decide_after)
					VALUES ($1, $2, $3, $4, true, now())
					ON CONFLICT (account_id) DO UPDATE SET record = EXCLUDED.record, record_version = EXCLUDED.record_version,
						own_record = true, updated_at = now(),
						decide_after = CASE WHEN analysis.location_inputs.record IS DISTINCT FROM EXCLUDED.record
							THEN coalesce(analysis.location_inputs.decide_after, now()) ELSE analysis.location_inputs.decide_after END
					WHERE analysis.location_inputs.record_version IS NULL OR EXCLUDED.record_version >= analysis.location_inputs.record_version`,
					id, core.PlatformCode(id), obs, r.Version)
			default:
				// The record states nothing now: what it stated before goes.
				// The row says the account has a record of its own.
				b.Queue(`INSERT INTO analysis.location_inputs (account_id, platform, record_version, own_record) VALUES ($1, $2, $3, true)
					ON CONFLICT (account_id) DO UPDATE SET record = NULL, record_version = EXCLUDED.record_version, own_record = true,
						updated_at = now(), decide_after = CASE WHEN analysis.location_inputs.record IS NOT NULL
							THEN coalesce(analysis.location_inputs.decide_after, now()) ELSE analysis.location_inputs.decide_after END
					WHERE analysis.location_inputs.record_version IS NULL OR EXCLUDED.record_version >= analysis.location_inputs.record_version`,
					id, core.PlatformCode(id), r.Version)
			}
		}
		res := tx.SendBatch(ctx, b)
		for i := 0; i < b.Len(); i++ {
			tag, err := res.Exec()
			if err != nil {
				return errors.Join(err, res.Close())
			}
			if counted[i] {
				written += int(tag.RowsAffected())
			}
		}
		return res.Close()
	})
	return written, err
}

// queueLocationNames writes what the authors' display names state, read at
// ingest (Item.AuthorLocation): a changed set queues the account for the
// decision job; a name that states nothing clears what an earlier one did.
// names: by account ID; erased accounts are left out by the caller.
func queueLocationNames(b *pgx.Batch, names map[string][]location.Observation) {
	if len(names) == 0 {
		return
	}
	ids := make([]string, 0, len(names))
	for id := range names {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	platforms, obs := make([]string, len(ids)), make([][]byte, len(ids))
	for i, id := range ids {
		platforms[i], obs[i] = core.PlatformCode(id), encodeObs(names[id])
	}
	// Names set and names cleared in one statement and in one order, the one
	// the accounts' own records are written in (UpsertLocationRecords): two
	// batches with the same people would else wait for each other. A name that
	// states nothing makes no row.
	b.Queue(`INSERT INTO analysis.location_inputs (account_id, platform, name, decide_after)
		SELECT u.id, u.platform, u.name, now() FROM unnest($1::text[], $2::text[], $3::jsonb[]) WITH ORDINALITY AS u(id, platform, name, i)
		WHERE u.name IS NOT NULL
			OR EXISTS (SELECT 1 FROM analysis.location_inputs l WHERE l.account_id = u.id AND l.name IS NOT NULL)
		ORDER BY u.i
		ON CONFLICT (account_id) DO UPDATE SET name = EXCLUDED.name, updated_at = now(),
			decide_after = coalesce(analysis.location_inputs.decide_after, now())
		WHERE analysis.location_inputs.name IS DISTINCT FROM EXCLUDED.name`, ids, platforms, obs)
}

// LocationDecideStats is what one round of the decision job did.
type LocationDecideStats struct {
	Decided int // accounts decided
	Known   int // of them, with a known location
	Changed int // locations that changed (queued for publishing)
}

// sigJSON is a published signal as stored.
type sigJSON struct {
	K int32   `json:"k"`
	C string  `json:"c"`
	S string  `json:"s,omitempty"`
	N int     `json:"n"`
	W float64 `json:"w"`
}

// locRow is an account's decided location as stored.
type locRow struct {
	basis               int16
	country, sub, city  *string
	confidence          float32
	signals             []byte
	platform, accountID string
	computedAt          time.Time
	handle, name        *string
	ownRecord           bool
}

// DecideLocations decides up to limit waiting accounts from all their
// stated observations (location.Decide). A known location is kept, and
// queued for publishing when it changed; an account that had one and lost
// it is kept as UNKNOWN (published only if a known one went out); an
// account with nothing known and no row writes nothing. Rows are taken
// SKIP LOCKED, so replicas share the work.
func (s *Store) DecideLocations(ctx context.Context, limit int) (LocationDecideStats, error) {
	var st LocationDecideStats
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT account_id, platform, record, name FROM analysis.location_inputs
			WHERE decide_after <= now() ORDER BY decide_after LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
		if err != nil {
			return err
		}
		type input struct {
			id, platform string
			obs          []location.Observation
		}
		var ins []input
		for rows.Next() {
			var in input
			var rec, name []byte
			if err := rows.Scan(&in.id, &in.platform, &rec, &name); err != nil {
				rows.Close()
				return err
			}
			a, err1 := decodeObs(rec)
			n, err2 := decodeObs(name)
			if err := errors.Join(err1, err2); err != nil {
				rows.Close()
				return err
			}
			in.obs = withName(a, n)
			ins = append(ins, in)
		}
		rows.Close()
		if err := rows.Err(); err != nil || len(ins) == 0 {
			return err
		}
		ids := make([]string, 0, len(ins))
		for _, in := range ins {
			ids = append(ids, in.id)
		}
		old := map[string]locRow{}
		rows, err = tx.Query(ctx, `SELECT account_id, basis, country, subdivision, city, confidence, signals
			FROM analysis.account_locations WHERE account_id = ANY($1) FOR UPDATE`, ids)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r locRow
			if err := rows.Scan(&r.accountID, &r.basis, &r.country, &r.sub, &r.city, &r.confidence, &r.signals); err != nil {
				rows.Close()
				return err
			}
			old[r.accountID] = r
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		b := &pgx.Batch{}
		for _, in := range ins {
			st.Decided++
			res := location.Decide(in.obs)
			known := res.Basis == analysisv1.LocationBasis_LOCATION_BASIS_STATED
			prev, had := old[in.id]
			if known {
				st.Known++
			}
			if !known && (!had || prev.basis == int16(analysisv1.LocationBasis_LOCATION_BASIS_UNKNOWN)) {
				continue // nothing known, and nothing known before
			}
			if !known {
				res = location.Result{Basis: analysisv1.LocationBasis_LOCATION_BASIS_UNKNOWN, Signals: res.Signals}
			}
			sigs := encodeSignals(res.Signals)
			conf := float32(math.Round(res.Confidence*1e4) / 1e4)
			if had && prev.basis == int16(res.Basis) && str(prev.country) == res.Country && str(prev.sub) == res.Subdivision &&
				str(prev.city) == res.City && prev.confidence == conf && bytes.Equal(normJSON(prev.signals), sigs) {
				continue
			}
			st.Changed++
			b.Queue(`INSERT INTO analysis.account_locations (account_id, platform, basis, country, subdivision, city, confidence, signals, computed_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now())
				ON CONFLICT (account_id) DO UPDATE SET basis = EXCLUDED.basis, country = EXCLUDED.country,
					subdivision = EXCLUDED.subdivision, city = EXCLUDED.city, confidence = EXCLUDED.confidence,
					signals = EXCLUDED.signals, computed_at = EXCLUDED.computed_at`,
				in.id, in.platform, int16(res.Basis), nilIfEmpty(res.Country), nilIfEmpty(res.Subdivision), nilIfEmpty(res.City),
				conf, sigs)
			b.Queue(`INSERT INTO analysis.location_publish_queue (account_id) VALUES ($1)`, in.id)
		}
		b.Queue(`UPDATE analysis.location_inputs SET decide_after = NULL WHERE account_id = ANY($1)`, ids)
		return tx.SendBatch(ctx, b).Close()
	})
	return st, err
}

// withName adds the observations of the name content records carry to the
// record's, leaving out those the record's own display name gave already
// (most often the same name, read twice).
func withName(rec, name []location.Observation) []location.Observation {
	out := slices.Clip(rec)
	for _, o := range name {
		if !slices.Contains(rec, o) {
			out = append(out, o)
		}
	}
	return out
}

// encodeSignals stores the signals in Decide's order, weights rounded.
func encodeSignals(sigs []location.Signal) []byte {
	js := make([]sigJSON, 0, len(sigs))
	for _, g := range sigs {
		js = append(js, sigJSON{K: int32(g.Kind), C: g.Country, S: g.Subdivision, N: g.Count, W: math.Round(g.Weight*1e4) / 1e4})
	}
	b, _ := json.Marshal(js)
	return b
}

// normJSON re-encodes stored signals as encodeSignals writes them (jsonb
// returns its own spacing and key order).
func normJSON(b []byte) []byte {
	var js []sigJSON
	if json.Unmarshal(b, &js) != nil {
		return nil
	}
	if js == nil {
		js = []sigJSON{}
	}
	out, _ := json.Marshal(js)
	return out
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// LocationDecideBacklog is how many accounts wait for the decision job.
func (s *Store) LocationDecideBacklog(ctx context.Context) (int64, error) {
	var n int64
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.location_inputs WHERE decide_after IS NOT NULL`).Scan(&n)
	return n, err
}

// LocationPublishStats is what one round of the publish job did.
type LocationPublishStats struct {
	Read       int // queued changes read
	Keys       int // distinct accounts among them
	Records    int // records written
	Tombstones int // accounts whose record was withdrawn (erased, or not public)
	Unchanged  int // records as last sent
	Skipped    int // unknown and never sent, not public, or not an account's lasting ID
}

// PublishLocations writes up to limit queued accounts' locations to the
// outbox when they changed since last sent: a known location; UNKNOWN only
// when a known one went out before. An account whose row is gone (erased)
// gets a tombstone if a record went out, and what was sent is forgotten.
// public (analysis.location.publish "public"): only accounts with a record
// of their own; another that went out before gets a tombstone. One pod at a
// time (an advisory lock).
func (s *Store) PublishLocations(ctx context.Context, limit int, public bool) (LocationPublishStats, error) {
	var st LocationPublishStats
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('analysis.location_publish'))`).Scan(&ok); err != nil || !ok {
			return err
		}
		waits, err := erasureWaits(ctx, tx, waitLocation)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `DELETE FROM analysis.location_publish_queue WHERE id IN (
				SELECT id FROM analysis.location_publish_queue ORDER BY id LIMIT $1)
			RETURNING account_id`, limit)
		if err != nil {
			return err
		}
		var ids []string
		seen := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			st.Read++
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil || len(ids) == 0 {
			return err
		}
		st.Keys = len(ids)
		locs, err := locationRows(ctx, tx, ids)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		var settled []int64 // the erasures' waits for these accounts
		for _, id := range ids {
			r, ok := locs[id]
			erased := !ok // only an erasure deletes a decided location
			if ok && public && !r.ownRecord {
				ok = false // withdrawn if it went out
			}
			if err := sendLocation(ctx, tx, id, r, ok, erased, now, &st); err != nil {
				return err
			}
			if len(waits) > 0 {
				settled = append(settled, waits[hex.EncodeToString(s.SubjectHash(id))]...)
			}
		}
		return settleWaits(ctx, tx, settled)
	})
	return st, err
}

// locationRows reads the accounts' decided locations with their latest
// handle and name (owner D-092) and whether they have a record of their
// own.
func locationRows(ctx context.Context, tx pgx.Tx, ids []string) (map[string]locRow, error) {
	rows, err := tx.Query(ctx, `SELECT l.account_id, l.platform, l.basis, l.country, l.subdivision, l.city, l.confidence, l.signals,
			l.computed_at, a.handle, a.display_name, coalesce(i.own_record, false)
		FROM analysis.account_locations l
		LEFT JOIN analysis.accounts a ON a.account_id = l.account_id
		LEFT JOIN analysis.location_inputs i ON i.account_id = l.account_id
		WHERE l.account_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]locRow{}
	for rows.Next() {
		var r locRow
		if err := rows.Scan(&r.accountID, &r.platform, &r.basis, &r.country, &r.sub, &r.city, &r.confidence, &r.signals,
			&r.computedAt, &r.handle, &r.name, &r.ownRecord); err != nil {
			return nil, err
		}
		out[r.accountID] = r
	}
	return out, rows.Err()
}

// sendLocation writes one account's record (present false: none to send)
// to the outbox if it changed since last sent. Each record sent takes the
// next version (its event ID "<account>:<version>"). A withdrawn record
// (a tombstone) keeps the account's version, so an event ID is never used
// twice; an erased account's (its row gone, erased: true) is forgotten.
func sendLocation(ctx context.Context, tx pgx.Tx, id string, r locRow, present, erased bool, now time.Time, st *LocationPublishStats) error {
	if isCode(id) && !erased {
		// A code is one day's ID of a person: no record goes out for it
		// since 25 Dec 2026, and one sent before stays as it is.
		st.Skipped++
		return nil
	}
	var last []byte
	version := 0
	err := tx.QueryRow(ctx, `SELECT version, hash FROM analysis.location_published WHERE account_id = $1 FOR UPDATE`, id).Scan(&version, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	} else if err != nil {
		return err
	}
	sent := last != nil
	if present && (r.basis == int16(analysisv1.LocationBasis_LOCATION_BASIS_UNKNOWN) && !sent || !accountKind(id)) {
		present = false
	}
	if !present {
		if sent {
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.outbox (topic, key, type, payload) VALUES ($1, $2, $3, NULL)`,
				topics.AnalysisAccountLocation, id, string(proto.MessageName(&analysisv1.AccountLocation{}))); err != nil {
				return err
			}
			st.Tombstones++
		} else {
			st.Skipped++
		}
		switch {
		case erased && version > 0:
			_, err = tx.Exec(ctx, `DELETE FROM analysis.location_published WHERE account_id = $1`, id)
		case sent:
			_, err = tx.Exec(ctx, `UPDATE analysis.location_published SET hash = NULL, published_at = $2 WHERE account_id = $1`, id, now)
		}
		return err
	}
	msg, err := locationRecord(r)
	if err != nil {
		return err
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	if sent && bytes.Equal(last, sum[:]) {
		st.Unchanged++
		return nil
	}
	version = nextVersion(version, now)
	msg.EventId = fmt.Sprintf("%s:%d", id, version)
	msg.ComputedAt = timestamppb.New(r.computedAt)
	msg.Provenance = &analysisv1.Provenance{Producer: Producer, ProducerVersion: ProducerVersion, AnalyzedAt: timestamppb.New(now),
		Purpose: "current", AnalysisVersion: uint32(version)} // #nosec G115 -- a count of changes
	if err := outbox(ctx, tx, topics.AnalysisAccountLocation, id, msg); err != nil {
		return err
	}
	st.Records++
	_, err = tx.Exec(ctx, `INSERT INTO analysis.location_published (account_id, version, hash, published_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (account_id) DO UPDATE SET version = EXCLUDED.version, hash = EXCLUDED.hash, published_at = EXCLUDED.published_at`,
		id, version, sum[:], now)
	return err
}

// accountKind reports whether a contract ID names an account
// ("fb:account:1"), the only kind the topic carries.
func accountKind(id string) bool {
	parts := strings.SplitN(id, ":", 3)
	return len(parts) == 3 && parts[1] == "account" && parts[0] != "" && parts[2] != ""
}

// locationRecord builds an account's record without what the hash leaves
// out (its event ID, computed_at and provenance).
func locationRecord(r locRow) (*analysisv1.AccountLocation, error) {
	var sigs []sigJSON
	if err := json.Unmarshal(r.signals, &sigs); err != nil {
		return nil, err
	}
	m := &analysisv1.AccountLocation{Platform: r.platform, AccountId: r.accountID, Basis: analysisv1.LocationBasis(r.basis),
		CountryCode: str(r.country), SubdivisionCode: str(r.sub), City: str(r.city), Confidence: r.confidence,
		AccountHandle: str(r.handle), AccountName: str(r.name)}
	for _, g := range sigs {
		m.Signals = append(m.Signals, &analysisv1.LocationSignal{Kind: analysisv1.LocationSignalKind(g.K), CountryCode: g.C,
			SubdivisionCode: g.S, Count: int32(min(g.N, math.MaxInt32)), Weight: float32(g.W)}) // #nosec G115 -- capped
	}
	return m, nil
}

// LocationPublishBacklog is how many accounts wait in the publish queue.
func (s *Store) LocationPublishBacklog(ctx context.Context) (int64, error) {
	var n int64
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.location_publish_queue`).Scan(&n)
	return n, err
}

// eraseLocation deletes what an erased account stated about where it is and
// its decided location, and queues the account so the publish job sends a
// tombstone if a record went out (D-098).
func eraseLocation(ctx context.Context, tx pgx.Tx, id string) (int64, error) {
	var n int64
	for _, q := range []string{
		`DELETE FROM analysis.location_inputs WHERE account_id = $1`,
		`DELETE FROM analysis.account_locations WHERE account_id = $1`,
	} {
		tag, err := tx.Exec(ctx, q, id)
		if err != nil {
			return n, err
		}
		n += tag.RowsAffected()
	}
	_, err := tx.Exec(ctx, `INSERT INTO analysis.location_publish_queue (account_id)
		SELECT $1 WHERE EXISTS (SELECT 1 FROM analysis.location_published WHERE account_id = $1)`, id)
	return n, err
}
