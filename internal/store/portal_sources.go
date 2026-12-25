package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// Each portal organisation's sources (portal.client_sources.v1, contracts
// v1.13.0, owner D-102): every page an organisation lists, its own and
// those it watches; the role is stored only and changes nothing. A record
// replaces the organisation's set. Every record is stored
// (analysis.portal_clients, analysis.portal_sources); while
// analysis.client_sources.apply is on, the set also counts: its pages are
// copied into analysis.client_sources (managed_by 'portal'), which drives
// the hot tier, the comments always read, alerts, the faces scope and the
// stats. Turning applying off removes the portal's rows there and keeps
// the sets. Each record is answered on analysis.client_sources_applied.v1
// (counts only). Account IDs and roles only: never a name, never logged.

// The roles a portal set gives its pages.
const (
	PortalOwn     = "own"
	PortalWatched = "watched"
)

// portalManaged marks the client_sources rows copied from a portal set.
const portalManaged = "portal"

// What storing a portal record did (the client_sources_records_total
// metric's outcome label).
const (
	ClientSetStored   = "stored"   // kept; applying is off, so it doesn't count yet
	ClientSetApplied  = "applied"  // kept and in effect
	ClientSetClosed   = "closed"   // the organisation is closed: no pages count
	ClientSetRepeated = "repeated" // the record held already: nothing changed
)

// ClientSet is one portal.client_sources.v1 record that passed the
// contract.
type ClientSet struct {
	ClientID string // the organisation's lower-case UUID
	EventID  string
	SentAt   time.Time
	Closed   bool
	Accounts []PortalAccount // the contract's form, each once
}

// PortalAccount is one page of a set.
type PortalAccount struct {
	ID   string // "<platform>:account:<id>"
	Role string // PortalOwn or PortalWatched
}

// ClientSetResult is what storing a record did, counts only.
type ClientSetResult struct {
	Outcome string
	// Pages in the held set, erased accounts left out; erased accounts left
	// out; pages added (or listed again) and dropped by this record.
	Accounts, LeftOut, Added, Removed int
}

// PortalSourceIDs gives the client_sources IDs a contract account counts
// under: a Facebook account also under its page ID ("fb:page:<id>"), the
// form fbs's records name it by.
func PortalSourceIDs(account string) []string {
	if rest, ok := strings.CutPrefix(account, "fb:account:"); ok {
		return []string{account, "fb:page:" + rest}
	}
	return []string{account}
}

// StoreClientSet stores a record in one transaction and, when apply is
// set, applies it in the same one; then it queues the acknowledgement. A
// record held already changes nothing. Erased accounts are left out, never
// stored under their own ID (this topic and lifecycle.erasure.v1 are not
// ordered).
func (s *Store) StoreClientSet(ctx context.Context, set ClientSet, apply bool) (ClientSetResult, error) {
	var res ClientSetResult
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		res = ClientSetResult{}
		// The erasure lock first (shared), then the organisation's row, in
		// the order an erasure takes them.
		ids := make([]string, 0, len(set.Accounts))
		for _, a := range set.Accounts {
			ids = append(ids, a.ID)
		}
		erased, err := s.suppressions(ctx, tx, ids)
		if err != nil {
			return err
		}
		held, err := lockPortalClient(ctx, tx, set.ClientID)
		if err != nil {
			return err
		}
		if held == set.EventID {
			res.Outcome = ClientSetRepeated
			return nil
		}
		keep, roles := []string{}, []string{}
		for _, a := range set.Accounts {
			if _, gone := erased[a.ID]; gone {
				continue
			}
			keep, roles = append(keep, a.ID), append(roles, a.Role)
		}
		res.LeftOut = len(set.Accounts) - len(keep)
		s.countReplaced("client_sources", res.LeftOut)
		active, err := activePortalSources(ctx, tx, set.ClientID)
		if err != nil {
			return err
		}
		inSet := map[string]bool{}
		for _, id := range keep {
			inSet[id] = true
			if !active[id] {
				res.Added++
			}
		}
		for id := range active {
			if !inSet[id] {
				res.Removed++
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.portal_sources (client_id, account_id, role)
				SELECT $1, a, r FROM unnest($2::text[], $3::text[]) AS x(a, r)
			ON CONFLICT (client_id, account_id) DO UPDATE SET role = EXCLUDED.role, removed_at = NULL,
				added_at = CASE WHEN portal_sources.removed_at IS NULL THEN portal_sources.added_at ELSE now() END`,
			set.ClientID, keep, roles); err != nil {
			return fmt.Errorf("portal sources: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.portal_sources SET removed_at = now()
			WHERE client_id = $1 AND removed_at IS NULL AND NOT (account_id = ANY($2))`, set.ClientID, keep); err != nil {
			return fmt.Errorf("portal sources: %w", err)
		}
		var sent *time.Time
		if !set.SentAt.IsZero() {
			sent = &set.SentAt
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.portal_clients SET event_id = $2, sent_at = $3, closed = $4,
				rejected_event_id = '', left_out = $5, updated_at = now() WHERE client_id = $1`,
			set.ClientID, set.EventID, sent, set.Closed, res.LeftOut); err != nil {
			return fmt.Errorf("portal clients: %w", err)
		}
		res.Accounts = len(keep)
		switch {
		case set.Closed:
			res.Outcome = ClientSetClosed
		case apply:
			res.Outcome = ClientSetApplied
		default:
			res.Outcome = ClientSetStored
		}
		if apply {
			if err := applyPortalClient(ctx, tx, set.ClientID); err != nil {
				return err
			}
		}
		return s.ackPortalClient(ctx, tx, set.ClientID, apply)
	})
	return res, err
}

// RejectClientSet notes an organisation's record that failed the contract
// (its set stays) and queues the acknowledgement naming it. A record that
// is the one held already changes nothing.
func (s *Store) RejectClientSet(ctx context.Context, clientID, eventID string, apply bool) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		held, err := lockPortalClient(ctx, tx, clientID)
		if err != nil || held == eventID {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.portal_clients SET rejected_event_id = $2, updated_at = now() WHERE client_id = $1`,
			clientID, eventID); err != nil {
			return fmt.Errorf("portal clients: %w", err)
		}
		return s.ackPortalClient(ctx, tx, clientID, apply)
	})
}

// SyncPortalSources brings client_sources in line with the switch when it
// turned since the last start: on, every organisation's set is copied in;
// off, the portal's rows are removed and the sets kept. Either way each
// organisation is acknowledged again. It gives whether the switch turned
// (or was set the first time) and how many organisations were acknowledged.
func (s *Store) SyncPortalSources(ctx context.Context, apply bool) (bool, int, error) {
	var turned bool
	var n int
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		turned, n = false, 0
		// One sync at a time, and none while a set is stored.
		if _, err := tx.Exec(ctx, `LOCK TABLE analysis.portal_sources_state IN EXCLUSIVE MODE`); err != nil {
			return err
		}
		var was bool
		err := tx.QueryRow(ctx, `SELECT applying FROM analysis.portal_sources_state`).Scan(&was)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			// First start: nothing was applied.
		case err != nil:
			return err
		case was == apply:
			return nil
		}
		turned = true
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.portal_sources_state (id, applying) VALUES (true, $1)
			ON CONFLICT (id) DO UPDATE SET applying = EXCLUDED.applying`, apply); err != nil {
			return err
		}
		if !apply {
			if _, err := tx.Exec(ctx, `DELETE FROM analysis.client_sources WHERE managed_by = $1`, portalManaged); err != nil {
				return fmt.Errorf("client sources: %w", err)
			}
		}
		rows, err := tx.Query(ctx, `SELECT client_id FROM analysis.portal_clients ORDER BY client_id`)
		if err != nil {
			return err
		}
		clients, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, c := range clients {
			if apply {
				if err := applyPortalClient(ctx, tx, c); err != nil {
					return err
				}
			}
			if err := s.ackPortalClient(ctx, tx, c, apply); err != nil {
				return err
			}
		}
		n = len(clients)
		return nil
	})
	return turned, n, err
}

// lockPortalClient makes the organisation's row if it is new, locks it and
// gives the record held ("" when none).
func lockPortalClient(ctx context.Context, tx pgx.Tx, clientID string) (string, error) {
	// Waits for a sync of the switch (SyncPortalSources) to finish.
	if _, err := tx.Exec(ctx, `LOCK TABLE analysis.portal_sources_state IN ROW SHARE MODE`); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.portal_clients (client_id) VALUES ($1) ON CONFLICT DO NOTHING`, clientID); err != nil {
		return "", fmt.Errorf("portal clients: %w", err)
	}
	var held string
	err := tx.QueryRow(ctx, `SELECT event_id FROM analysis.portal_clients WHERE client_id = $1 FOR UPDATE`, clientID).Scan(&held)
	return held, err
}

func activePortalSources(ctx context.Context, tx pgx.Tx, clientID string) (map[string]bool, error) {
	rows, err := tx.Query(ctx, `SELECT account_id FROM analysis.portal_sources WHERE client_id = $1 AND removed_at IS NULL`, clientID)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// applyPortalClient makes the organisation's client_sources rows from the
// portal its held set's pages, each under every ID it counts under
// (PortalSourceIDs). A row our team keeps (managed_by NULL) stays ours.
func applyPortalClient(ctx context.Context, tx pgx.Tx, clientID string) error {
	active, err := activePortalSources(ctx, tx, clientID)
	if err != nil {
		return err
	}
	ids := []string{}
	for a := range active {
		ids = append(ids, PortalSourceIDs(a)...)
	}
	if len(ids) > 0 {
		// The client's row (client_sources needs it); named by its ID, as
		// the portal sends no names.
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ($1, $1) ON CONFLICT DO NOTHING`, clientID); err != nil {
			return fmt.Errorf("clients: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM analysis.client_sources WHERE client_id = $1 AND managed_by = $2 AND NOT (source_id = ANY($3))`,
		clientID, portalManaged, ids); err != nil {
		return fmt.Errorf("client sources: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.client_sources (client_id, source_id, managed_by)
		SELECT $1, unnest($2::text[]), $3 ON CONFLICT DO NOTHING`, clientID, ids, portalManaged); err != nil {
		return fmt.Errorf("client sources: %w", err)
	}
	return nil
}

// ackPortalClient queues the organisation's acknowledgement on
// analysis.client_sources_applied.v1: the record held, its state (closed;
// applied while applying is on; else stored), the latest record passed
// over, and the counts. No account IDs.
func (s *Store) ackPortalClient(ctx context.Context, tx pgx.Tx, clientID string, apply bool) error {
	var held, rejected string
	var closed bool
	var leftOut, version int
	if err := tx.QueryRow(ctx, `UPDATE analysis.portal_clients SET ack_version = analysis.next_version(ack_version) WHERE client_id = $1
		RETURNING event_id, rejected_event_id, closed, left_out, ack_version`, clientID).Scan(&held, &rejected, &closed, &leftOut, &version); err != nil {
		return fmt.Errorf("portal clients: %w", err)
	}
	var accounts int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM analysis.portal_sources WHERE client_id = $1 AND removed_at IS NULL`,
		clientID).Scan(&accounts); err != nil {
		return err
	}
	if held == "" {
		// No record has passed: no set is held.
		accounts, leftOut = 0, 0
	}
	state := analysisv1.ClientSourcesState_CLIENT_SOURCES_STATE_STORED
	switch {
	case closed:
		state, accounts = analysisv1.ClientSourcesState_CLIENT_SOURCES_STATE_CLOSED, 0
	case apply:
		state = analysisv1.ClientSourcesState_CLIENT_SOURCES_STATE_APPLIED
	}
	now := time.Now()
	msg := &analysisv1.ClientSourcesApplied{
		EventId:         fmt.Sprintf("%s:applied:%d", clientID, version),
		ClientId:        clientID,
		AppliedEventId:  held,
		State:           state,
		RejectedEventId: rejected,
		Accounts:        uint32(max(accounts, 0)), // #nosec G115 -- a count of pages
		LeftOut:         uint32(max(leftOut, 0)),  // #nosec G115 -- a count of pages
		DecidedAt:       timestamppb.New(now),
		Provenance: &analysisv1.Provenance{Producer: Producer, ProducerVersion: ProducerVersion, AnalyzedAt: timestamppb.New(now),
			Purpose: "current", AnalysisVersion: uint32(max(version, 0))}, // #nosec G115 -- a count of acknowledgements
	}
	return outbox(ctx, tx, topics.AnalysisClientSourcesApplied, clientID, msg)
}

// erasePortalSource is an erased account's part in the portal's sets
// (D-098): each organisation's row for it takes the replacement ID and is
// marked removed (an erased account never counts), the set is applied
// again while applying is on, and the organisation is acknowledged. It
// gives the rows changed.
func (s *Store) erasePortalSource(ctx context.Context, tx pgx.Tx, id, rep string) (int64, error) {
	// Where the set holds the replacement already (only if a suppression
	// went missing: a stored set leaves an erased ID out), the erased row
	// goes rather than clash with it; either way the erased ID never stays.
	rows, err := tx.Query(ctx, `WITH old AS (
			SELECT client_id, removed_at IS NULL AS active FROM analysis.portal_sources WHERE account_id = $1 FOR UPDATE),
		gone AS (
			DELETE FROM analysis.portal_sources p USING old
			WHERE p.client_id = old.client_id AND p.account_id = $1
				AND EXISTS (SELECT 1 FROM analysis.portal_sources q WHERE q.client_id = old.client_id AND q.account_id = $2)
			RETURNING p.client_id),
		moved AS (
			UPDATE analysis.portal_sources p SET account_id = $2, removed_at = coalesce(p.removed_at, now())
			FROM old WHERE p.client_id = old.client_id AND p.account_id = $1
				AND NOT EXISTS (SELECT 1 FROM analysis.portal_sources q WHERE q.client_id = old.client_id AND q.account_id = $2)
			RETURNING p.client_id)
		SELECT old.client_id, old.active FROM old
		WHERE old.client_id IN (SELECT client_id FROM gone UNION ALL SELECT client_id FROM moved)`, id, rep)
	if err != nil {
		return 0, fmt.Errorf("erase portal_sources: %w", err)
	}
	type hit struct {
		client string
		active bool
	}
	hits, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (hit, error) {
		var h hit
		return h, r.Scan(&h.client, &h.active)
	})
	if err != nil || len(hits) == 0 {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE analysis.portal_sources_state IN ROW SHARE MODE`); err != nil {
		return 0, err
	}
	var apply bool
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT applying FROM analysis.portal_sources_state), false)`).Scan(&apply); err != nil {
		return 0, err
	}
	for _, h := range hits {
		if h.active {
			if _, err := tx.Exec(ctx, `UPDATE analysis.portal_clients SET left_out = left_out + 1, updated_at = now() WHERE client_id = $1`,
				h.client); err != nil {
				return 0, fmt.Errorf("erase portal_clients: %w", err)
			}
		}
		if apply {
			if err := applyPortalClient(ctx, tx, h.client); err != nil {
				return 0, err
			}
		}
		if err := s.ackPortalClient(ctx, tx, h.client, apply); err != nil {
			return 0, err
		}
	}
	return int64(len(hits)), nil
}
