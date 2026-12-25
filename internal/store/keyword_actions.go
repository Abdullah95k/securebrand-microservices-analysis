package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// KeywordAction is one of the portal's keyword actions
// (portal.keyword_actions.v1, contracts v1.10.0), as kept in
// analysis.keyword_actions.
type KeywordAction struct {
	ActionID   string
	Action     string // add | pin | unpin | block | unblock | remove
	OccurredAt time.Time
	// Who acted: the portal's opaque user ID, staff_admin, staff_team,
	// org_admin or org_member, and their entity.
	ActorUserID, ActorRole, ActorEntityID, Surface, ClientBuild string
	// As sent.
	KeywordID, Spelling, Group, Language, EntityID, Reason string
	// Refused: why it was refused before a term was found (organisation,
	// listed, unknown_keyword, invalid_term); it is then only kept.
	Refused string
	// Target: the term it acts on: its group ("" for every group), key,
	// spelling and kind; to pin or block, its language (and to pin, its
	// script, keyword ID and entity); By and Note for the override.
	Target Override
}

// Keyword action outcomes (analysis.keyword_actions.outcome; the label of
// sb_analysis_keyword_actions_total).
const (
	// ActionApplied: it changed something.
	ActionApplied = "applied"
	// ActionUnchanged: it was already so (pinned, blocked, nothing to lift).
	ActionUnchanged = "unchanged"
	// ActionReplayed: kept before; it changes nothing again.
	ActionReplayed = "replayed"
	// ActionStale: a later action on the same term was applied first
	// (actions are keyed by their ID, so two on one term may come out of
	// order); it changes nothing.
	ActionStale = "stale"
	// RefusedPrefix starts a refusal: refused_<why>.
	RefusedPrefix = "refused_"
)

// Refusals found here.
const (
	refusedBlocked = RefusedPrefix + "blocked"
	refusedGroup   = RefusedPrefix + "unknown_group"
	refusedTerm    = RefusedPrefix + "unknown_keyword"
)

// KeywordTerm finds the discovered term a keyword ID names, as the target
// of an action: its group, key, spelling, kind, language (the ID's) and
// script. It reports false when no term has that ID.
func (s *Store) KeywordTerm(ctx context.Context, id string) (Override, bool, error) {
	o := Override{KeywordID: id}
	var language string
	err := s.DB.QueryRow(ctx, `SELECT grp, term, spelling, kind, coalesce(language, ''), coalesce(script, '')
		FROM analysis.discovered_keywords WHERE keyword_id = $1`, id).
		Scan(&o.Group, &o.Term, &o.Spelling, &o.Kind, &language, &o.Script)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, false, nil
	}
	if o.Language = keywordLanguage(id); o.Language == "" {
		o.Language = language
	}
	return o, err == nil, err
}

// ApplyKeywordAction keeps a portal keyword action and applies it to its
// term, in one transaction (one at a time across replicas), and reports
// the outcome. An action kept before is a replay and changes nothing; so
// does one older than an action already applied to the same term (stale).
// Then:
//   - add, pin: pins the term (a pin needs a group of the owner's list;
//     add creates the term when discovery has not found it); refused when
//     the term is blocked in its group or in every group;
//   - unpin, unblock: lifts the live pin or block;
//   - block: blocks the term in its group, or in every group, lifting a
//     pin there;
//   - remove: lifts a pin and records a person's reject, so the term ends
//     now (the lifecycle withdraws it) and may be found again: the model
//     is not asked about it before askAgainAfter, unless its items grow.
//
// The lifecycle pass that follows (SettleDiscovered) publishes the
// changes. With KeywordOutcomes the action is answered in the same
// transaction, a replay with its first outcome.
func (s *Store) ApplyKeywordAction(ctx context.Context, a KeywordAction, askAgainAfter time.Duration) (string, error) {
	outcome := ""
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := lockKeywordActions(ctx, tx); err != nil {
			return err
		}
		if s.KeywordOutcomes {
			// Also one refused as malformed: its first outcome stays.
			if done, err := answeredBefore(ctx, tx, a.ActionID); err != nil || done {
				outcome = ActionReplayed
				return err
			}
		}
		var seen bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.keyword_actions WHERE action_id = $1)`, a.ActionID).
			Scan(&seen); err != nil {
			return err
		}
		if seen {
			outcome = ActionReplayed
			return nil
		}
		var err error
		if outcome, err = applyKeywordAction(ctx, tx, a, askAgainAfter); err != nil {
			return err
		}
		var grp, term *string
		if a.Refused == "" {
			grp, term = &a.Target.Group, &a.Target.Term
		}
		var at time.Time
		if err := tx.QueryRow(ctx, `INSERT INTO analysis.keyword_actions (action_id, action, occurred_at, actor_user_id, actor_role,
				actor_entity_id, surface, client_build, keyword_id, spelling, grp, language, entity_id, reason, target_grp, target_term, outcome)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17) RETURNING applied_at`,
			a.ActionID, a.Action, a.OccurredAt, a.ActorUserID, a.ActorRole, a.ActorEntityID, a.Surface, a.ClientBuild, a.KeywordID,
			a.Spelling, a.Group, a.Language, a.EntityID, a.Reason, grp, term, outcome).Scan(&at); err != nil || !s.KeywordOutcomes {
			return err
		}
		return keepKeywordOutcome(ctx, tx, a.ActionID, outcome, a.termID(), at)
	})
	return outcome, err
}

func applyKeywordAction(ctx context.Context, tx pgx.Tx, a KeywordAction, askAgainAfter time.Duration) (string, error) {
	if a.Refused != "" {
		return RefusedPrefix + a.Refused, nil
	}
	t := a.Target
	t.ActionID = a.ActionID
	var later bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.keyword_actions WHERE target_grp = $1 AND target_term = $2
			AND occurred_at > $3 AND outcome IN ('applied', 'unchanged'))`, t.Group, t.Term, a.OccurredAt).Scan(&later); err != nil {
		return "", err
	}
	if later {
		return ActionStale, nil
	}
	switch a.Action {
	case "add", "pin":
		var blocked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.keyword_overrides WHERE action = 'block' AND lifted_at IS NULL
				AND term = $2 AND grp IN ('', $1))`, t.Group, t.Term).Scan(&blocked); err != nil {
			return "", err
		}
		if blocked {
			return refusedBlocked, nil
		}
		t.Action = "pin"
		return addInSavepoint(ctx, tx, t)
	case "block":
		t.Action = "block"
		return addInSavepoint(ctx, tx, t)
	case "unpin", "unblock":
		t.Action = a.Action[2:]
		return lifted(liftOverride(ctx, tx, t))
	case "remove":
		return removeTerm(ctx, tx, a, t, askAgainAfter)
	}
	return "", errors.New("keyword action " + a.ActionID + ": unknown action " + a.Action)
}

// addInSavepoint pins or blocks in a savepoint, so a block that lifted a
// pin and then found the term already blocked leaves the pin as it was.
func addInSavepoint(ctx context.Context, tx pgx.Tx, o Override) (string, error) {
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		_, err := addOverride(ctx, sp, o)
		return err
	})
	switch {
	case errors.Is(err, ErrOverrideExists):
		return ActionUnchanged, nil
	case errors.Is(err, ErrNoGroup):
		return refusedGroup, nil
	case err != nil:
		return "", err
	}
	return ActionApplied, nil
}

func lifted(ok bool, err error) (string, error) {
	switch {
	case err != nil:
		return "", err
	case ok:
		return ActionApplied, nil
	}
	return ActionUnchanged, nil
}

// removeTerm ends a discovered term now: lifts its pin and records a
// person's reject (the action's ID as the request), asked again no sooner
// than askAgainAfter from the action. A blocked or active term keeps its
// state here: the lifecycle pass that follows decides it, so it counts the
// change.
func removeTerm(ctx context.Context, tx pgx.Tx, a KeywordAction, t Override, askAgainAfter time.Duration) (string, error) {
	var language, script string
	var items, authors, sources int
	err := tx.QueryRow(ctx, `SELECT coalesce(language, ''), coalesce(script, ''), items, authors, sources
		FROM analysis.discovered_keywords WHERE grp = $1 AND term = $2 FOR UPDATE`, t.Group, t.Term).
		Scan(&language, &script, &items, &authors, &sources)
	if errors.Is(err, pgx.ErrNoRows) {
		return refusedTerm, nil
	}
	if err != nil {
		return "", err
	}
	t.Action = "pin"
	if _, err := liftOverride(ctx, tx, t); err != nil {
		return "", err
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO analysis.discovered_keyword_decisions (grp, term, decided_at, decision, accepted, to_grp,
			language, script, reason, items, authors, sources, model, prompt_version, request_id)
		VALUES ($1, $2, $3, 'reject', false, $1, nullif($4, ''), nullif($5, ''), nullif($6, ''), $7, $8, $9, 'person',
			'portal.keyword_actions.v1', $10::uuid)
		RETURNING decision_id`, t.Group, t.Term, a.OccurredAt, language, script, a.Reason, items, authors, sources, a.ActionID).
		Scan(&id); err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `UPDATE analysis.discovered_keywords SET decision_id = $3, decided_at = $4, asked_items = items,
			next_ask_at = $5, state = CASE WHEN state IN ('blocked', 'active') THEN state ELSE 'rejected' END, updated_at = now()
		WHERE grp = $1 AND term = $2`, t.Group, t.Term, id, a.OccurredAt, a.OccurredAt.Add(askAgainAfter))
	if err != nil {
		return "", err
	}
	return ActionApplied, nil
}
