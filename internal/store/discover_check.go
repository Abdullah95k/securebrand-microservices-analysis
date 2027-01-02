package store

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The model check and the lifecycle of discovered terms (REQ-027, PR 2).

// DueTerm is a discovered term waiting for the model.
type DueTerm struct {
	Group, Term, Kind, Source, Spelling, Entity, State string
	Items, Authors, Sources                            int
	Trend                                              float64
}

// DiscoveryDue returns up to limit terms for the model, never asked first,
// then the most items: terms never decided (candidates, and a pinned term
// once unpinned) not deferred; rejected terms found again
// on day once AskAgain has passed (next_ask_at) or their items reached
// factor times those they were rejected on; accepted or active terms due
// for their recheck. Pinned and blocked terms are never asked.
func (s *Store) DiscoveryDue(ctx context.Context, now, day time.Time, factor float64, limit int) ([]DueTerm, error) {
	rows, err := s.DB.Query(ctx, `SELECT d.grp, d.term, d.kind, d.source, d.spelling, d.entity_id, d.state, d.items, d.authors, d.sources, d.trend
		FROM analysis.discovered_keywords d
		WHERE NOT EXISTS (SELECT 1 FROM analysis.keyword_overrides o WHERE o.lifted_at IS NULL AND o.term = d.term
				AND (o.grp = d.grp OR (o.action = 'block' AND o.grp = '')))
			AND ((d.decision_id IS NULL AND d.state <> 'blocked' AND (d.next_ask_at IS NULL OR d.next_ask_at <= $1))
				OR (d.state = 'rejected' AND d.evidence_day = $2 AND (d.next_ask_at <= $1 OR d.items >= $3 * d.asked_items))
				OR (d.state IN ('accepted', 'active') AND d.next_ask_at <= $1))
		ORDER BY d.decision_id IS NULL DESC, d.items DESC, d.grp, d.term
		LIMIT $4`, now, Date(day), factor, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (DueTerm, error) {
		var t DueTerm
		err := r.Scan(&t.Group, &t.Term, &t.Kind, &t.Source, &t.Spelling, &t.Entity, &t.State, &t.Items, &t.Authors, &t.Sources, &t.Trend)
		return t, err
	})
}

// DeferDiscovery puts off terms the model left out of its answer.
func (s *Store) DeferDiscovery(ctx context.Context, keys [][2]string, until time.Time) error {
	if len(keys) == 0 {
		return nil
	}
	grps, terms := make([]string, len(keys)), make([]string, len(keys))
	for i, k := range keys {
		grps[i], terms[i] = k[0], k[1]
	}
	_, err := s.DB.Exec(ctx, `UPDATE analysis.discovered_keywords d SET next_ask_at = $3, updated_at = now()
		FROM unnest($1::text[], $2::text[]) AS u(g, t) WHERE d.grp = u.g AND d.term = u.t`, grps, terms, until)
	return err
}

// DiscoveryDecision is the model's answer on one term.
type DiscoveryDecision struct {
	// Group and Term: the row asked about; ToGroup: the group the model
	// put it in (the same, or another group shown).
	Group, Term, ToGroup, Entity string
	Accept                       bool // the model's decision
	// Accepted: Accept, a relevance high enough and no flag.
	Accepted                         bool
	Relevance                        float64
	Generic, Spam, Unsafe, Ambiguous bool
	Language, Script, Reason         string
	// The evidence the model saw.
	Items, Authors, Sources int
	Trend                   float64
	// KeywordID: contracts.KeywordID of ToGroup, the language and the
	// spelling; Score: the relevance times the evidence.
	KeywordID string
	Score     float64
}

// DecisionMeta is what every decision of one request shares.
type DecisionMeta struct {
	At            time.Time
	Model, Prompt string
	Request       uuid.UUID
	AskAgainAfter time.Duration // after a reject (or a move to another group)
	RecheckAfter  time.Duration // after an accept
}

// RecordDiscoveryDecisions keeps every decision (append-only) and applies
// it to its term: accepted (the lifecycle then makes it active, within the
// caps) or rejected, when to ask again, its language, script, ambiguity,
// score and keyword ID (set once, if no other term holds it; the language
// and script it was set with then stay, since the ID holds the language,
// while every decision keeps the model's answer). An accepted
// term the model put in another group is accepted there (a new row, or
// the existing one) and rejected where it was found. A blocked or active
// term keeps its state: the lifecycle pass that follows decides it, so it
// counts the change.
func (s *Store) RecordDiscoveryDecisions(ctx context.Context, meta DecisionMeta, ds []DiscoveryDecision) error {
	if len(ds) == 0 {
		return nil
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		for _, d := range ds {
			decision := "reject"
			if d.Accept {
				decision = "accept"
			}
			var id int64
			if err := tx.QueryRow(ctx, `INSERT INTO analysis.discovered_keyword_decisions (grp, term, decided_at, decision, accepted, to_grp,
					entity_id, relevance, generic, spam, unsafe, ambiguous, language, script, reason, items, authors, sources, trend, model,
					prompt_version, request_id)
				VALUES ($1, $2, $3, $4, $5, $6, nullif($7, ''), $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)
				RETURNING decision_id`,
				d.Group, d.Term, meta.At, decision, d.Accepted, d.ToGroup, d.Entity, d.Relevance, d.Generic, d.Spam, d.Unsafe, d.Ambiguous,
				d.Language, d.Script, d.Reason, d.Items, d.Authors, d.Sources, d.Trend, meta.Model, meta.Prompt, meta.Request).Scan(&id); err != nil {
				return err
			}
			here := d.Accepted && (d.ToGroup == "" || d.ToGroup == d.Group)
			next := meta.At.Add(meta.AskAgainAfter)
			if here {
				next = meta.At.Add(meta.RecheckAfter)
			}
			kid := ""
			if here {
				kid = d.KeywordID
			}
			if _, err := tx.Exec(ctx, `UPDATE analysis.discovered_keywords SET decision_id = $3, decided_at = $4, asked_items = items,
					next_ask_at = $5, language = CASE WHEN keyword_id IS NULL THEN $6 ELSE language END,
					script = CASE WHEN keyword_id IS NULL THEN $7 ELSE script END, ambiguous = $8, score = $9,
					keyword_id = coalesce(keyword_id, CASE WHEN $10 <> '' AND NOT EXISTS (SELECT 1 FROM analysis.discovered_keywords x
						WHERE x.keyword_id = $10) THEN $10 END),
					state = CASE WHEN state IN ('blocked', 'active') THEN state WHEN $11 THEN 'accepted' ELSE 'rejected' END,
					version = CASE WHEN state = 'active' THEN analysis.next_version(version) ELSE version END, updated_at = now()
				WHERE grp = $1 AND term = $2`,
				d.Group, d.Term, id, meta.At, next, d.Language, d.Script, d.Ambiguous, d.Score, kid, here); err != nil {
				return err
			}
			if !d.Accepted || here {
				continue
			}
			// Accepted in another group: there, as a term of its own.
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.discovered_keywords (grp, term, kind, source, spelling, entity_id, items, authors,
					sources, trend, lift, evidence_day, last_matched_at, home_posts, away_posts, away_accounts, times, compared_at, everyday,
					decision_id, decided_at, asked_items, next_ask_at, language, script, ambiguous, score, keyword_id, state)
				SELECT $3, term, kind, source, spelling, entity_id, items, authors, sources, trend, lift, evidence_day, last_matched_at,
					home_posts, away_posts, away_accounts, times, compared_at, everyday, $4, $5, items, $6, $7, $8, $9, $10,
					CASE WHEN NOT EXISTS (SELECT 1 FROM analysis.discovered_keywords x WHERE x.keyword_id = $11) THEN $11 END, 'accepted'
				FROM analysis.discovered_keywords WHERE grp = $1 AND term = $2
				ON CONFLICT (grp, term) DO UPDATE SET decision_id = EXCLUDED.decision_id, decided_at = EXCLUDED.decided_at,
					asked_items = EXCLUDED.asked_items, next_ask_at = EXCLUDED.next_ask_at,
					language = CASE WHEN analysis.discovered_keywords.keyword_id IS NULL THEN EXCLUDED.language
						ELSE analysis.discovered_keywords.language END,
					script = CASE WHEN analysis.discovered_keywords.keyword_id IS NULL THEN EXCLUDED.script
						ELSE analysis.discovered_keywords.script END,
					ambiguous = EXCLUDED.ambiguous, score = EXCLUDED.score,
					keyword_id = coalesce(analysis.discovered_keywords.keyword_id, EXCLUDED.keyword_id),
					last_matched_at = GREATEST(analysis.discovered_keywords.last_matched_at, EXCLUDED.last_matched_at),
					state = CASE WHEN analysis.discovered_keywords.state IN ('blocked', 'active') THEN analysis.discovered_keywords.state
						ELSE 'accepted' END,
					version = CASE WHEN analysis.discovered_keywords.state = 'active'
						THEN analysis.next_version(analysis.discovered_keywords.version) ELSE analysis.discovered_keywords.version END,
					updated_at = now()`,
				d.Group, d.Term, d.ToGroup, id, meta.At, meta.At.Add(meta.RecheckAfter), d.Language, d.Script, d.Ambiguous, d.Score,
				d.KeywordID); err != nil {
				return err
			}
		}
		return nil
	})
}

// Lifecycle holds the rules of active terms. MaxPerGroup and MaxActive
// at 0 mean no cap (the owner's D-095).
type Lifecycle struct {
	ExpireAfter time.Duration
	MaxPerGroup int
	MaxActive   int
	// Publish: write the changes to analysis.discovered_keywords.v1 in the
	// same transaction; off, they wait (nothing is lost).
	Publish bool
	// Everyday: the comparison with posts from abroad counts
	// (analysis.keywords.discover.everyday.apply): an everyday word goes out
	// as ambiguous, and a new term waits until it has been compared.
	Everyday bool
}

// Settled counts what one lifecycle pass changed.
type Settled struct {
	// Activated: terms that became active; Deactivated: active terms that
	// stopped (expired, blocked, pushed out of the caps, rechecked and
	// rejected); Expired and Blocked: terms newly in those states.
	Activated, Deactivated, Expired, Blocked, Changed int
	// Published: records written for analysis.discovered_keywords.v1 for
	// active terms; Withdrawn: tombstones for terms no longer active, each
	// after a last record that has already expired (not counted in
	// Published).
	Published, Withdrawn int
	// Overrides: records written for analysis.keyword_overrides.v1 (pins
	// and blocks set or lifted); OverridesWaiting: overrides set before
	// their language was kept whose term has none, kept off the topic.
	Overrides, OverridesWaiting int
	// Everyday: active terms that became an everyday word for the
	// collectors, or stopped being one. Waiting: accepted terms that wait to
	// be compared first.
	Everyday, Waiting int
	// Skipped: another replica was settling.
	Skipped bool
}

// SettleDiscovered applies the lifecycle to every discovered term, from
// its latest decision and the live pins and blocks:
//   - blocked (a live block in its group or in every group): never active;
//   - pinned (a live pin in its group): always active, no expiry, outside
//     the caps;
//   - never decided: a candidate; rejected by its latest decision, or its
//     keyword ID held by another term: rejected;
//   - accepted, but no matching item for ExpireAfter: expired (it comes
//     back, without a new model call, when items match it again);
//   - otherwise accepted, and active (when a cap is set, only among the
//     MaxPerGroup best of its group by score and the MaxActive best in
//     all). With l.Everyday a term that was never compared with posts from
//     abroad stays accepted until it is; one already active goes on.
//
// The score is the decision's relevance times the term's latest evidence
// (1 - e^(-items/20)). The version grows when a term becomes or stops
// being active, and when an active term's score or expiry changes (it is
// published again). With l.Publish, every change since the last
// publication goes to analysis.discovered_keywords.v1 in the same
// transaction (publishDiscovered), and so does every pin and block set or
// lifted, to analysis.keyword_overrides.v1 (publishOverrides).
func (s *Store) SettleDiscovered(ctx context.Context, now time.Time, l Lifecycle) (Settled, error) {
	var out Settled
	perGroup, total := l.MaxPerGroup, l.MaxActive
	if perGroup <= 0 {
		perGroup = math.MaxInt32 // no cap (D-095)
	}
	if total <= 0 {
		total = math.MaxInt32
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, lockDiscover).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			out.Skipped = true
			return nil
		}
		if err := tx.QueryRow(ctx, `WITH base AS (
				SELECT d.grp, d.term, d.state AS old_state, d.last_matched_at, d.keyword_id,
					$5 AND d.compared_at IS NULL AND d.state <> 'active' AS uncompared,
					EXISTS (SELECT 1 FROM analysis.keyword_overrides o WHERE o.lifted_at IS NULL AND o.action = 'block' AND o.term = d.term
						AND o.grp IN ('', d.grp)) AS blocked,
					EXISTS (SELECT 1 FROM analysis.keyword_overrides o WHERE o.lifted_at IS NULL AND o.action = 'pin' AND o.term = d.term
						AND o.grp = d.grp) AS pinned,
					k.decision_id IS NOT NULL AS decided,
					coalesce(k.accepted AND coalesce(k.to_grp, d.grp) = d.grp, false) AS ok,
					-- real, as stored: an unchanged score is not written again.
					(CASE WHEN k.relevance IS NOT NULL THEN k.relevance * (1 - exp(-d.items / 20.0)) END)::real AS new_score
				FROM analysis.discovered_keywords d
				LEFT JOIN analysis.discovered_keyword_decisions k ON k.decision_id = d.decision_id),
			st AS (
				SELECT *, CASE
					WHEN blocked THEN 'blocked'
					WHEN pinned THEN 'pinned'
					WHEN NOT decided THEN 'candidate'
					WHEN NOT ok OR keyword_id IS NULL THEN 'rejected'
					WHEN last_matched_at IS NULL OR last_matched_at < $1::timestamptz - make_interval(secs => $2) THEN 'expired'
					WHEN uncompared THEN 'waiting'
					ELSE 'eligible' END AS s
				FROM base),
			ranked AS (
				SELECT grp, term, new_score, row_number() OVER (PARTITION BY grp ORDER BY new_score DESC NULLS LAST, term) AS rn
				FROM st WHERE s = 'eligible'),
			capped AS (
				SELECT grp, term, row_number() OVER (ORDER BY new_score DESC NULLS LAST, grp, term) AS rn FROM ranked WHERE rn <= $3),
			final AS (
				SELECT st.grp, st.term, st.old_state, st.new_score, CASE
						WHEN st.s = 'pinned' THEN 'active'
						WHEN st.s = 'eligible' AND c.rn <= $4 THEN 'active'
						WHEN st.s IN ('eligible', 'waiting') THEN 'accepted'
						ELSE st.s END AS new_state,
					st.s = 'waiting' AS waiting,
					CASE WHEN st.s IN ('eligible', 'expired', 'waiting') THEN st.last_matched_at + make_interval(secs => $2) END AS new_expires
				FROM st LEFT JOIN capped c ON c.grp = st.grp AND c.term = st.term),
			upd AS (
				UPDATE analysis.discovered_keywords d SET state = f.new_state, expires_at = f.new_expires, score = f.new_score,
					version = CASE WHEN (d.state = 'active') <> (f.new_state = 'active')
						OR (f.new_state = 'active' AND (d.expires_at IS DISTINCT FROM f.new_expires
							OR abs(coalesce(d.score, 0) - coalesce(f.new_score, 0)) >= 0.01)) THEN analysis.next_version(d.version) ELSE d.version END,
					updated_at = now()
				FROM final f
				WHERE d.grp = f.grp AND d.term = f.term AND (d.state <> f.new_state OR d.expires_at IS DISTINCT FROM f.new_expires
					OR d.score IS DISTINCT FROM f.new_score)
				RETURNING f.old_state, f.new_state)
			SELECT count(*) FILTER (WHERE new_state = 'active' AND old_state <> 'active'),
				count(*) FILTER (WHERE old_state = 'active' AND new_state <> 'active'),
				count(*) FILTER (WHERE new_state = 'expired' AND old_state <> 'expired'),
				count(*) FILTER (WHERE new_state = 'blocked' AND old_state <> 'blocked'),
				count(*) FILTER (WHERE new_state <> old_state), (SELECT count(*) FROM final WHERE waiting)
			FROM upd`, now, l.ExpireAfter.Seconds(), perGroup, total, l.Everyday).
			Scan(&out.Activated, &out.Deactivated, &out.Expired, &out.Blocked, &out.Changed, &out.Waiting); err != nil {
			return err
		}
		var err error
		if out.Everyday, err = settleEveryday(ctx, tx, l.Everyday); err != nil {
			return err
		}
		if !l.Publish {
			return nil
		}
		if out.Published, out.Withdrawn, err = publishDiscovered(ctx, tx, now); err != nil {
			return err
		}
		out.Overrides, out.OverridesWaiting, err = publishOverrides(ctx, tx, now)
		return err
	})
	return out, err
}

// Override is a pin or a block by a person.
type Override struct {
	// Group: "" blocks in every group (a pin needs a group).
	Group, Term, Spelling, Kind string
	Action                      string // pin | block
	By, Note                    string
	// Language: the term's, as set (kept with the override, for
	// analysis.keyword_overrides.v1). For a pin, also its script and
	// keyword ID (the term discovery adds).
	Language, Script, KeywordID string
	// ActionID: the portal.keyword_actions.v1 action setting or lifting
	// it ("" from the CLI).
	ActionID string
	// EntityID: for a pin the portal adds, the tracked entity the term is
	// about (kept on a term that has none).
	EntityID string
}

// Override errors.
var (
	ErrOverrideExists = errors.New("the term is already pinned or blocked there; lift that first")
	ErrNoGroup        = errors.New("no listed keyword has that group")
)

// AddKeywordOverride pins or blocks a term. A pin needs a group of the
// owner's list, and adds the term (source pinned) when discovery has not
// found it. Blocking a pinned term lifts the pin. It reports whether a pin
// was lifted.
func (s *Store) AddKeywordOverride(ctx context.Context, o Override) (bool, error) {
	lifted := false
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var err error
		lifted, err = addOverride(ctx, tx, o)
		return err
	})
	return lifted, err
}

// addOverride is AddKeywordOverride in the caller's transaction; on an
// error the caller rolls back (a block may have lifted a pin first).
func addOverride(ctx context.Context, tx pgx.Tx, o Override) (bool, error) {
	if o.Group != "" {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.keywords WHERE grp = $1 AND listed)`, o.Group).Scan(&ok); err != nil {
			return false, err
		}
		if !ok {
			return false, ErrNoGroup
		}
	}
	lifted := false
	if o.Action == "block" {
		tag, err := tx.Exec(ctx, `UPDATE analysis.keyword_overrides SET lifted_at = now(), lifted_by = $3,
				lifted_by_action = nullif($4, ''), version = analysis.next_version(version)
			WHERE grp = $1 AND term = $2 AND action = 'pin' AND lifted_at IS NULL`, o.Group, o.Term, o.By, o.ActionID)
		if err != nil {
			return false, err
		}
		lifted = tag.RowsAffected() > 0
	}
	tag, err := tx.Exec(ctx, `INSERT INTO analysis.keyword_overrides (grp, term, spelling, action, by_whom, note, language, set_by_action)
		VALUES ($1, $2, $3, $4, $5, nullif($6, ''), nullif($7, ''), nullif($8, '')) ON CONFLICT DO NOTHING`,
		o.Group, o.Term, o.Spelling, o.Action, o.By, o.Note, o.Language, o.ActionID)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, ErrOverrideExists
	}
	if o.Action != "pin" {
		return lifted, nil
	}
	_, err = tx.Exec(ctx, `INSERT INTO analysis.discovered_keywords (grp, term, kind, source, spelling, language, script, keyword_id, entity_id)
		VALUES ($1, $2, $3, 'pinned', $4, $5, $6,
			CASE WHEN NOT EXISTS (SELECT 1 FROM analysis.discovered_keywords x WHERE x.keyword_id = $7) THEN $7 END, $8)
		ON CONFLICT (grp, term) DO UPDATE SET
			language = CASE WHEN analysis.discovered_keywords.keyword_id IS NULL THEN EXCLUDED.language
				ELSE analysis.discovered_keywords.language END,
			script = CASE WHEN analysis.discovered_keywords.keyword_id IS NULL THEN EXCLUDED.script
				ELSE analysis.discovered_keywords.script END,
			keyword_id = coalesce(analysis.discovered_keywords.keyword_id, EXCLUDED.keyword_id),
			entity_id = CASE WHEN analysis.discovered_keywords.entity_id = '' THEN EXCLUDED.entity_id
				ELSE analysis.discovered_keywords.entity_id END,
			updated_at = now()`,
		o.Group, o.Term, o.Kind, o.Spelling, o.Language, o.Script, o.KeywordID, o.EntityID)
	return lifted, err
}

// LiftKeywordOverride lifts a live pin or block (o's group, term and
// action; the row stays, with who lifted it, when, and the portal's action
// if any). It reports whether there was one.
func (s *Store) LiftKeywordOverride(ctx context.Context, o Override) (bool, error) {
	return liftOverride(ctx, s.DB, o)
}

// liftOverride is LiftKeywordOverride on q (the pool or a transaction).
func liftOverride(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, o Override) (bool, error) {
	tag, err := q.Exec(ctx, `UPDATE analysis.keyword_overrides SET lifted_at = now(), lifted_by = $4,
			lifted_by_action = nullif($5, ''), version = analysis.next_version(version)
		WHERE grp = $1 AND term = $2 AND action = $3 AND lifted_at IS NULL`, o.Group, o.Term, o.Action, o.By, o.ActionID)
	return tag.RowsAffected() > 0, err
}

// ScanSnippetItems calls fn for every visible stored item created in
// [from, to), as ScanDiscoveryItems does, but never a comment held unread:
// extracts for the model come only from items analysis reads.
func (s *Store) ScanSnippetItems(ctx context.Context, from, to time.Time, groups []string, fn func(DiscoveryItem) error) error {
	return s.scanDiscovery(ctx, from, to, groups, false, fn)
}
