package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// overrideLanguages are the contract's languages of a term.
var overrideLanguages = map[string]bool{"ar": true, "ar-Latn": true, "ckb": true, "kmr": true, "en": true}

// publishOverrides writes every pin and block changed since it was last
// published (set, or lifted) to the outbox for
// analysis.keyword_overrides.v1 (contracts v1.10.0, compacted, key
// kwo:<n>), in the caller's transaction: its record at its version, a
// lifted one with lifted_at. An override set before its language was kept
// takes that of its term (in its group; for a block on every group, in
// any); with none, it waits off the topic, counted in waiting. It reports
// the records written.
func publishOverrides(ctx context.Context, tx pgx.Tx, now time.Time) (records, waiting int, err error) {
	rows, err := tx.Query(ctx, `SELECT o.override_id, o.grp, o.spelling, o.action, coalesce(o.note, ''), o.created_at,
			coalesce(o.set_by_action, ''), o.lifted_at, coalesce(o.lifted_by_action, ''), o.version, coalesce(o.language, ''),
			coalesce((SELECT d.keyword_id FROM analysis.discovered_keywords d
				WHERE d.term = o.term AND (o.grp = '' OR d.grp = o.grp) AND d.keyword_id IS NOT NULL
				ORDER BY d.grp = o.grp DESC, d.grp LIMIT 1), '')
		FROM analysis.keyword_overrides o
		WHERE o.version > o.published_version
		ORDER BY o.override_id`)
	if err != nil {
		return 0, 0, err
	}
	type change struct {
		id, version int64
		msg         *analysisv1.KeywordOverride
	}
	changes, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (change, error) {
		var c change
		var grp, spelling, action, note, setBy, liftedBy, language, termID string
		var created time.Time
		var lifted *time.Time
		if err := r.Scan(&c.id, &grp, &spelling, &action, &note, &created, &setBy, &lifted, &liftedBy, &c.version, &language,
			&termID); err != nil {
			return c, err
		}
		if language == "" {
			language = keywordLanguage(termID)
		}
		if !overrideLanguages[language] {
			return c, nil
		}
		key := fmt.Sprintf("kwo:%d", c.id)
		kind := analysisv1.KeywordOverrideKind_KEYWORD_OVERRIDE_KIND_BLOCK
		if action == "pin" {
			kind = analysisv1.KeywordOverrideKind_KEYWORD_OVERRIDE_KIND_PIN
		}
		v := uint32(c.version) // #nosec G115 -- an override's change count
		c.msg = &analysisv1.KeywordOverride{EventId: fmt.Sprintf("%s:%d", key, c.version), OverrideId: key, Kind: kind,
			Group: grp, Language: language, Spelling: spelling, Note: note, CreatedAt: timestamppb.New(created),
			SetByActionId: setBy, LiftedAt: ts(lifted), LiftedByActionId: liftedBy, Version: v,
			Provenance: &analysisv1.Provenance{Producer: Producer, ProducerVersion: ProducerVersion, AnalyzedAt: timestamppb.New(now),
				Purpose: "current", AnalysisVersion: v}}
		if grp != "" {
			c.msg.KeywordId = contracts.KeywordID(grp, language, spelling)
		}
		if setBy != "" && !uuidRE.MatchString(setBy) {
			c.msg.SetByActionId = ""
		}
		if liftedBy != "" && !uuidRE.MatchString(liftedBy) {
			c.msg.LiftedByActionId = ""
		}
		return c, nil
	})
	if err != nil {
		return 0, 0, err
	}
	for _, c := range changes {
		if c.msg == nil {
			waiting++
			continue
		}
		if err := outbox(ctx, tx, topics.AnalysisKeywordOverrides, c.msg.GetOverrideId(), c.msg); err != nil {
			return records, waiting, err
		}
		records++
		if _, err := tx.Exec(ctx, `UPDATE analysis.keyword_overrides SET published_version = GREATEST(published_version, $2)
			WHERE override_id = $1`, c.id, c.version); err != nil {
			return records, waiting, err
		}
	}
	return records, waiting, nil
}
