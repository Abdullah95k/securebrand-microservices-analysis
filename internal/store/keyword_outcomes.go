package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// The portal's keyword actions are answered on
// analysis.keyword_action_outcomes.v1 (contracts v1.17.0, keyed by the
// action's ID) when KeywordOutcomes is on: applied, unchanged, or refused
// with a class. One outcome per action: its first is kept in
// analysis.keyword_action_outcomes and sent again unchanged. The keyword ID
// in it holds the spelling, so it is never logged.

// keywordRefusals are the contract's classes, as kept.
var keywordRefusals = map[string]analysisv1.KeywordActionRefusal{
	"not_allowed":   analysisv1.KeywordActionRefusal_KEYWORD_ACTION_REFUSAL_NOT_ALLOWED,
	"listed":        analysisv1.KeywordActionRefusal_KEYWORD_ACTION_REFUSAL_LISTED,
	"not_found":     analysisv1.KeywordActionRefusal_KEYWORD_ACTION_REFUSAL_NOT_FOUND,
	"blocked":       analysisv1.KeywordActionRefusal_KEYWORD_ACTION_REFUSAL_BLOCKED,
	"unknown_group": analysisv1.KeywordActionRefusal_KEYWORD_ACTION_REFUSAL_UNKNOWN_GROUP,
	"invalid":       analysisv1.KeywordActionRefusal_KEYWORD_ACTION_REFUSAL_INVALID,
	"superseded":    analysisv1.KeywordActionRefusal_KEYWORD_ACTION_REFUSAL_SUPERSEDED,
}

// keywordResult turns a kept outcome (analysis.keyword_actions.outcome)
// into the answer's result and class.
func keywordResult(outcome string) (result, reason string) {
	switch outcome {
	case ActionApplied, ActionUnchanged:
		return outcome, ""
	case ActionStale:
		return "refused", "superseded"
	case RefusedPrefix + "organisation":
		return "refused", "not_allowed"
	case RefusedPrefix + "listed":
		return "refused", "listed"
	case refusedTerm:
		return "refused", "not_found"
	case refusedBlocked:
		return "refused", "blocked"
	case refusedGroup:
		return "refused", "unknown_group"
	}
	return "refused", "invalid"
}

// TermLanguage is the language a term is kept with: Arabic written in Latin
// letters is "ar-Latn", and the other way round.
func TermLanguage(language, script string) string {
	switch {
	case language == "ar" && script == "latin":
		return "ar-Latn"
	case language == "ar-Latn" && script == "arabic":
		return "ar"
	}
	return language
}

// termID is the keyword ID of the term an action names: as sent, or made
// from its words; empty when there is no single term (a block over every
// group) or the words make none.
func (a KeywordAction) termID() string {
	if a.Spelling == "" {
		return a.KeywordID
	}
	if a.Group == "" || a.Language == "" {
		return ""
	}
	id := contracts.KeywordID(a.Group, TermLanguage(a.Language, textnorm.SpellingScript(a.Spelling)), strings.Join(strings.Fields(a.Spelling), " "))
	if !contracts.ValidKeywordID(id) {
		return ""
	}
	return id
}

// keepKeywordOutcome keeps an action's outcome unless it has one, then
// queues the one it has.
func keepKeywordOutcome(ctx context.Context, tx pgx.Tx, actionID, outcome, keywordID string, decided time.Time) error {
	result, reason := keywordResult(outcome)
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.keyword_action_outcomes (action_id, result, reason, keyword_id, decided_at)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT (action_id) DO NOTHING`, actionID, result, reason, keywordID, decided); err != nil {
		return fmt.Errorf("keyword action outcome: %w", err)
	}
	_, err := sendKeywordOutcome(ctx, tx, actionID)
	return err
}

// sendKeywordOutcome queues an action's kept outcome, if it has one.
func sendKeywordOutcome(ctx context.Context, tx pgx.Tx, actionID string) (bool, error) {
	var result, reason, keywordID string
	var decided time.Time
	err := tx.QueryRow(ctx, `SELECT result, reason, keyword_id, decided_at FROM analysis.keyword_action_outcomes WHERE action_id = $1`,
		actionID).Scan(&result, &reason, &keywordID, &decided)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("keyword action outcome: %w", err)
	}
	msg := &analysisv1.KeywordActionOutcome{
		EventId:   actionID + ":outcome",
		ActionId:  actionID,
		KeywordId: keywordID,
		DecidedAt: timestamppb.New(decided),
		// The same every time it is sent: analyzed when decided.
		Provenance: &analysisv1.Provenance{Producer: Producer, ProducerVersion: ProducerVersion, AnalyzedAt: timestamppb.New(decided),
			Purpose: "current", AnalysisVersion: 1},
	}
	switch result {
	case ActionApplied:
		msg.Result = analysisv1.KeywordActionResult_KEYWORD_ACTION_RESULT_APPLIED
	case ActionUnchanged:
		msg.Result = analysisv1.KeywordActionResult_KEYWORD_ACTION_RESULT_UNCHANGED
	default:
		msg.Result, msg.Reason = analysisv1.KeywordActionResult_KEYWORD_ACTION_RESULT_REFUSED, keywordRefusals[reason]
	}
	return true, outbox(ctx, tx, topics.AnalysisKeywordActionOutcomes, actionID, msg)
}

// RefuseKeywordRecord answers a keyword action whose record fails the
// contract but names a well-formed action ID: refused as invalid, unless it
// was answered before.
func (s *Store) RefuseKeywordRecord(ctx context.Context, actionID string) error {
	if !s.KeywordOutcomes {
		return nil
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := lockKeywordActions(ctx, tx); err != nil {
			return err
		}
		if done, err := answeredBefore(ctx, tx, actionID); err != nil || done {
			return err
		}
		return keepKeywordOutcome(ctx, tx, actionID, RefusedPrefix+"invalid_term", "", time.Now())
	})
}

// answeredBefore sends an action's first outcome again: the one kept, or
// for an action applied before outcomes were, the one it had then. It
// reports false for an action never seen.
func answeredBefore(ctx context.Context, tx pgx.Tx, actionID string) (bool, error) {
	if sent, err := sendKeywordOutcome(ctx, tx, actionID); err != nil || sent {
		return sent, err
	}
	n, err := answerKept(ctx, tx, actionID)
	return n > 0, err
}

// answerKept gives the kept actions without an outcome theirs (actionID
// empty: all of them, at most keptBatch), and queues it.
func answerKept(ctx context.Context, tx pgx.Tx, actionID string) (int, error) {
	rows, err := tx.Query(ctx, `SELECT a.action_id, a.keyword_id, a.spelling, a.grp, a.language, a.outcome, a.applied_at
		FROM analysis.keyword_actions a LEFT JOIN analysis.keyword_action_outcomes o USING (action_id)
		WHERE o.action_id IS NULL AND ($1 = '' OR a.action_id = $1) ORDER BY a.applied_at, a.action_id LIMIT $2`, actionID, keptBatch)
	if err != nil {
		return 0, err
	}
	type kept struct {
		KeywordAction
		outcome string
		at      time.Time
	}
	ks, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (kept, error) {
		var k kept
		err := r.Scan(&k.ActionID, &k.KeywordID, &k.Spelling, &k.Group, &k.Language, &k.outcome, &k.at)
		return k, err
	})
	if err != nil {
		return 0, err
	}
	for _, k := range ks {
		if err := keepKeywordOutcome(ctx, tx, k.ActionID, k.outcome, k.termID(), k.at); err != nil {
			return 0, err
		}
	}
	return len(ks), nil
}

// keptBatch: how many kept actions are answered in one transaction.
const keptBatch = 500

// AnswerKeptKeywordActions answers the actions applied before outcomes were
// on, once, and returns how many.
func (s *Store) AnswerKeptKeywordActions(ctx context.Context) (int, error) {
	total := 0
	for s.KeywordOutcomes {
		n := 0
		err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			err := lockKeywordActions(ctx, tx)
			if err == nil {
				n, err = answerKept(ctx, tx, "")
			}
			return err
		})
		if err != nil {
			return total, err
		}
		if total += n; n < keptBatch {
			break
		}
	}
	return total, nil
}

// lockKeywordActions has the portal's keyword actions applied and answered
// one at a time, across replicas.
func lockKeywordActions(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('analysis.keyword_actions'))`)
	return err
}
