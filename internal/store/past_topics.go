package store

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// TopicUses counts the readings that carry each topic: the past ones, and
// this database's own current ones.
func (s *Store) TopicUses(ctx context.Context) (map[string]int, error) {
	rows, err := s.DB.Query(ctx, `SELECT t, sum(n)::bigint FROM (
			SELECT t, count(*) AS n FROM analysis.past_readings p, jsonb_array_elements_text(coalesce(p.result->'topics', '[]')) AS t GROUP BY t
			UNION ALL
			SELECT t, count(*) FROM analysis.analyses a, unnest(a.topics) AS t WHERE a.is_current AND a.taken_from IS NULL GROUP BY t
			UNION ALL
			SELECT topic, items FROM analysis.topic_uses_left) x
		WHERE NOT starts_with(t, '@') GROUP BY t`)
	if err != nil {
		return nil, fmt.Errorf("topic uses: %w", err)
	}
	out := map[string]int{}
	var id string
	var n int
	_, err = pgx.ForEachRow(rows, []any{&id, &n}, func() error {
		out[id] = n
		return nil
	})
	return out, err
}

// TopicsReadTwice are the texts that have a past reading and one of this
// database's own, unchanged between the two, with the topics of both.
func (s *Store) TopicsReadTwice(ctx context.Context) ([]taxonomy.TwiceRead, error) {
	rows, err := s.DB.Query(ctx, `SELECT split_part(p.content_id, ':', 2) = 'post',
			ARRAY(SELECT jsonb_array_elements_text(coalesce(p.result->'topics', '[]'))), coalesce(a.topics, '{}')
		FROM analysis.past_readings p
		JOIN analysis.content_index i ON i.content_id = p.content_id AND i.analyzed_hash = p.input_hash
		JOIN analysis.analyses a ON a.created_at = i.created_at AND a.content_id = i.content_id AND a.is_current AND a.taken_from IS NULL AND NOT a.refused`)
	if err != nil {
		return nil, fmt.Errorf("topics read twice: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (t taxonomy.TwiceRead, err error) {
		err = r.Scan(&t.Post, &t.Past, &t.Now)
		return t, err
	})
}

// PlanTopics plans how the topics of an earlier list come back into today's
// (taxonomy.PlanPast). uses are TopicUses.
func (s *Store) PlanTopics(ctx context.Context, then []taxonomy.Decided, uses map[string]int) (*taxonomy.PastPlan, error) {
	return planTopics(ctx, s.DB, then, uses)
}

func planTopics(ctx context.Context, q querier, then []taxonomy.Decided, uses map[string]int) (*taxonomy.PastPlan, error) {
	now, err := decidedTopics(ctx, q, "")
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT alias_key, topic_id FROM analysis.topic_aliases`)
	if err != nil {
		return nil, err
	}
	owner := map[string]string{}
	var key, id string
	if _, err := pgx.ForEachRow(rows, []any{&key, &id}, func() error {
		owner[key] = id
		return nil
	}); err != nil {
		return nil, err
	}
	return taxonomy.PlanPast(then, now, owner, uses, func(d taxonomy.Decided) []string {
		var ks []string
		for _, n := range []string{d.EN, d.AR} {
			if k := textnorm.TopicKey(n); k != "" {
				ks = append(ks, k)
			}
		}
		return ks
	}), nil
}

// RestoreTopics brings the decisions of an earlier topic list back, in one
// transaction: the plan is made of the list as it is then. Topics that fewer
// than least readings carry, and that were proposed fewer than proposed times
// since, come back as candidates. Those brought back have the source
// "archive"; each change is published as ever. It returns the plan and the
// new version of the list, "" when nothing changed.
func (s *Store) RestoreTopics(ctx context.Context, then []taxonomy.Decided, uses map[string]int, least, proposed int) (*taxonomy.PastPlan, string, error) {
	var plan *taxonomy.PastPlan
	var version string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockTopics); err != nil {
			return err
		}
		var err error
		if plan, err = planTopics(ctx, tx, then, uses); err != nil {
			return err
		}
		held := plan.Held(least, proposed)
		var up, down []TopicDecision
		for _, t := range plan.Past { // parents first
			if t.To == "" {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.topics (topic_id, parent_id, name_en, name_ar, status, source, ord, seen)
				VALUES ($1, NULLIF($2,''), $3, NULLIF($4,''), 'candidate', $5, (SELECT coalesce(max(ord), 0) + 1 FROM analysis.topics), $6)
				ON CONFLICT (topic_id) DO UPDATE SET source = EXCLUDED.source, name_en = EXCLUDED.name_en, name_ar = EXCLUDED.name_ar,
					seen = EXCLUDED.seen, updated_at = now()`, t.ID, t.Parent, t.EN, t.AR, PastArchive, t.Seen); err != nil {
				return fmt.Errorf("topic %s: %w", t.ID, err)
			}
			if err := addAliases(ctx, tx, t.ID, t.EN, t.AR); err != nil {
				return err
			}
			if t.To == TopicActive && !held[t.ID] {
				up = append(up, TopicDecision{ID: t.ID, Action: "approve"})
			}
		}
		for _, t := range slices.Concat(plan.Past, plan.Today) {
			switch t.To {
			case TopicMerged:
				down = append(down, TopicDecision{ID: t.ID, Action: "merge", Into: t.Into})
			case TopicRejected:
				down = append(down, TopicDecision{ID: t.ID, Action: "reject"})
			}
		}
		slices.SortStableFunc(down, func(a, b TopicDecision) int { return taxonomy.Depth(b.ID) - taxonomy.Depth(a.ID) })
		var events []*analysisv1.TopicUpdate
		for _, d := range slices.Concat(up, down) {
			ev, _, err := s.applyTopic(ctx, tx, d)
			if err != nil {
				return fmt.Errorf("topic %s (%s): %w", d.ID, d.Action, err)
			}
			events = append(events, ev...)
		}
		if len(events) == 0 {
			return nil
		}
		if version, err = publishTopics(ctx, tx, events, "past readings"); err != nil {
			return err
		}
		// A list that the workers couldn't load is never left behind.
		tax, err := loadTaxonomy(ctx, tx)
		if err != nil {
			return err
		}
		if want := len(plan.After(held)); tax.Len() != want {
			return fmt.Errorf("topics: %d of the %d on the list have a place in it", tax.Len(), want)
		}
		return nil
	})
	return plan, version, err
}

// WaitingCandidates counts the names and the topics that were seen often
// enough and wait for the curation.
func (s *Store) WaitingCandidates(ctx context.Context, entitySeen, topicSeen int) (entities, topics int, err error) {
	err = s.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.entity_candidates WHERE status = 'pending' AND seen >= $1),
		(SELECT count(*) FROM analysis.topics WHERE status = 'candidate' AND seen >= $2)`, entitySeen, topicSeen).Scan(&entities, &topics)
	return entities, topics, err
}
