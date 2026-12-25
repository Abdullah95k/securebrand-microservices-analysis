package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// The portal's face actions are answered on analysis.face_action_outcomes.v1
// (contracts v1.13.0, keyed by the action's ID): applied, or refused with a
// class. One outcome per action: its first is kept in
// analysis.face_action_outcomes and sent again unchanged (the same event ID,
// result, reason and decided_at) whenever the action is read again. No
// names and no text: the engine's message is never sent.

// Results of a face action, as kept.
const (
	FaceOutcomeApplied = "applied"
	FaceOutcomeRefused = "refused"
)

// faceOutcome keeps an action's outcome unless it has one already, then
// queues its first outcome.
func faceOutcome(ctx context.Context, tx pgx.Tx, actionID, result, reason string) error {
	return faceOutcomeAt(ctx, tx, actionID, result, reason, 0, time.Time{})
}

// faceOutcomeAt is faceOutcome with the group the action made (0: none) and
// the time it was decided (zero: now).
func faceOutcomeAt(ctx context.Context, tx pgx.Tx, actionID, result, reason string, made int64, decided time.Time) error {
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.face_action_outcomes (action_id, event_id, result, reason, group_id, decided_at)
		VALUES ($1, $1 || ':outcome', $2, $3, nullif($4::bigint, 0), coalesce($5, now())) ON CONFLICT (action_id) DO NOTHING`,
		actionID, result, reason, made, nilIfZero(decided)); err != nil {
		return fmt.Errorf("face action outcome: %w", err)
	}
	_, err := sendFaceOutcome(ctx, tx, actionID)
	return err
}

// sendFaceOutcome queues an action's kept outcome, if it has one.
func sendFaceOutcome(ctx context.Context, tx pgx.Tx, actionID string) (bool, error) {
	var eventID, result, reason string
	var decided time.Time
	var made *int64
	err := tx.QueryRow(ctx, `SELECT event_id, result, reason, group_id, decided_at FROM analysis.face_action_outcomes WHERE action_id = $1`,
		actionID).Scan(&eventID, &result, &reason, &made, &decided)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("face action outcome: %w", err)
	}
	msg := &analysisv1.FaceActionOutcome{
		EventId:   eventID,
		ActionId:  actionID,
		Result:    analysisv1.FaceActionResult_FACE_ACTION_RESULT_APPLIED,
		DecidedAt: timestamppb.New(decided),
		GroupId:   idStr("fg:", made),
		// The same every time it is sent: analyzed when decided.
		Provenance: &analysisv1.Provenance{Producer: Producer, ProducerVersion: ProducerVersion, AnalyzedAt: timestamppb.New(decided),
			Purpose: "current", AnalysisVersion: 1},
	}
	if result == FaceOutcomeRefused {
		msg.Result, msg.Reason = analysisv1.FaceActionResult_FACE_ACTION_RESULT_REFUSED, faceRefusalReason(reason)
	}
	return true, outbox(ctx, tx, topics.AnalysisFaceActionOutcomes, actionID, msg)
}

// faceRefusalReason maps a kept class to the contract's.
func faceRefusalReason(class string) analysisv1.FaceActionRefusal {
	switch class {
	case RefusedOutOfScope:
		return analysisv1.FaceActionRefusal_FACE_ACTION_REFUSAL_OUT_OF_SCOPE
	case RefusedNotFound:
		return analysisv1.FaceActionRefusal_FACE_ACTION_REFUSAL_NOT_FOUND
	case RefusedNotOpen:
		return analysisv1.FaceActionRefusal_FACE_ACTION_REFUSAL_PROPOSAL_NOT_OPEN
	case RefusedNotAllowed:
		return analysisv1.FaceActionRefusal_FACE_ACTION_REFUSAL_NOT_ALLOWED
	case RefusedInvalid:
		return analysisv1.FaceActionRefusal_FACE_ACTION_REFUSAL_INVALID
	}
	return analysisv1.FaceActionRefusal_FACE_ACTION_REFUSAL_CONFLICT
}

// legacyRefusalClass is the class of a refusal kept before classes were
// (contracts v1.13.0): a malformed ID is invalid; one by an organisation's
// user is out of scope, the class that tells it nothing about a face; one
// by our team, a conflict (reload and try again).
func legacyRefusalClass(reason, role string) string {
	switch {
	case reason == "invalid_id":
		return RefusedInvalid
	case strings.HasPrefix(role, "org_"):
		return RefusedOutOfScope
	}
	return RefusedConflict
}

// ResendFaceOutcome sends a portal face action's first outcome again when
// it was decided before, and reports whether it was. An action decided
// before outcomes were kept is given one once, from what was kept: applied
// (analysis.face_actions), or refused (analysis.face_action_refusals,
// legacyRefusalClass), decided when it was. One refused as not built (F5
// part 1) wasn't decided: it is tried again.
func (s *Store) ResendFaceOutcome(ctx context.Context, actionID string) (bool, error) {
	var sent bool
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var err error
		if sent, err = sendFaceOutcome(ctx, tx, actionID); err != nil || sent {
			return err
		}
		var reason, role string
		var at time.Time
		err = tx.QueryRow(ctx, `SELECT reason, actor_role, refused_at FROM analysis.face_action_refusals
			WHERE action_id = $1 AND reason <> $2`, actionID, notBuilt).Scan(&reason, &role, &at)
		switch {
		case err == nil:
			sent = true
			return faceOutcomeAt(ctx, tx, actionID, FaceOutcomeRefused, legacyRefusalClass(reason, role), 0, at)
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		err = tx.QueryRow(ctx, `SELECT created_at FROM analysis.face_actions WHERE action_id = $1`, actionID).Scan(&at)
		switch {
		case err == nil:
			sent = true
			return faceOutcomeAt(ctx, tx, actionID, FaceOutcomeApplied, "", 0, at)
		case errors.Is(err, pgx.ErrNoRows):
			return nil
		}
		return err
	})
	return sent, err
}

// RefuseFaceRecord answers a portal face action whose record fails the
// contract but names a well-formed action ID: refused as invalid. Its first
// outcome stays: answered before, it is sent again unchanged.
func (s *Store) RefuseFaceRecord(ctx context.Context, actionID string) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		return faceOutcome(ctx, tx, actionID, FaceOutcomeRefused, RefusedInvalid)
	})
}

func nilIfZero(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
