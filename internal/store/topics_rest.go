package store

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// mayRest are the topics t of the list that may rest, joined to it before
// $1: not one of the taxonomy file, not one a person decided on, and none
// with a sub-topic on the list, which would lose its place.
const mayRest = `t.status = 'active' AND t.source IN ('model', '` + PastArchive + `') AND t.updated_at < $1
	AND NOT EXISTS (SELECT 1 FROM analysis.taxonomy_versions v WHERE v.note LIKE 'owner %' AND v.created_at IN (t.approved_at, t.updated_at))
	AND NOT EXISTS (SELECT 1 FROM analysis.topics k WHERE k.parent_id = t.topic_id AND k.status = 'active')`

// TopicsUse is how much this database read since a time, and how often the
// topics that may rest stand in it.
type TopicsUse struct {
	// Read are the texts, pictures and videos read. Readings taken over
	// aren't in it: they carried no list.
	Read int
	// Topics are the uses of each topic that may rest. One used more often
	// than the largest share asked about isn't counted to its end.
	Topics map[string]int
}

// Below gives the topics that stand in less than share of what was read, and
// how often they do.
func (u TopicsUse) Below(share float64) (ids []string, uses int) {
	for id, n := range u.Topics {
		if float64(n) < share*float64(u.Read) {
			ids, uses = append(ids, id), uses+n
		}
	}
	return ids, uses
}

// TopicsUse counts, for shares up to share, the use since a time of the
// topics that were on the list by then and may rest. A file that was only
// perceived was asked for no topic, so it doesn't count as read.
func (s *Store) TopicsUse(ctx context.Context, since time.Time, share float64) (TopicsUse, error) {
	u := TopicsUse{Topics: map[string]int{}}
	if err := s.DB.QueryRow(ctx, `SELECT (SELECT coalesce(sum(items), 0) FROM analysis.provider_requests
				WHERE created_at >= $1 AND status = 'done' AND route = ANY($2))
			+ (SELECT count(*) FROM analysis.media_analyses WHERE analyzed_at >= $1 AND taxonomy_version <> '')`,
		since, []string{core.RouteComment, core.RoutePost}).Scan(&u.Read); err != nil {
		return u, fmt.Errorf("topics use: %w", err)
	}
	most := int(math.Ceil(share * float64(u.Read)))
	// Each topic's texts are looked up by the index on topics and only as
	// far as needed; the pictures and videos are few enough to go through.
	rows, err := s.DB.Query(ctx, `WITH m AS (
			SELECT topic, count(*) AS n FROM analysis.media_analyses a, jsonb_array_elements_text(
				CASE WHEN jsonb_typeof(a.result->'topics') = 'array' THEN a.result->'topics' ELSE '[]' END) AS topic
			WHERE a.analyzed_at >= $1 GROUP BY topic)
		SELECT t.topic_id, coalesce(m.n, 0) + (SELECT count(*) FROM (SELECT 1 FROM analysis.analyses a
				WHERE a.topics @> ARRAY[t.topic_id] AND a.is_current AND a.taken_from IS NULL AND a.analyzed_at >= $1 LIMIT $2) x)
			+ (SELECT coalesce(sum(l.items), 0) FROM analysis.topic_uses_left l WHERE l.topic = t.topic_id AND l.day >= ($1 AT TIME ZONE $3)::date)::bigint
		FROM analysis.topics t LEFT JOIN m ON m.topic = t.topic_id WHERE `+mayRest, since, most, s.Loc.String())
	if err != nil {
		return u, fmt.Errorf("topics use: %w", err)
	}
	var id string
	var n int
	if _, err := pgx.ForEachRow(rows, []any{&id, &n}, func() error {
		u.Topics[id] = n
		return nil
	}); err != nil {
		return u, fmt.Errorf("topics use: %w", err)
	}
	return u, nil
}

// RestTopics takes topics off the list until enough new texts propose them,
// those of ids that still may rest and joined the list before since. Nothing
// is published and no reading changes: to everybody else they are the topics
// they were. It returns the new version of the list ("" when it is unchanged)
// and how many rest.
func (s *Store) RestTopics(ctx context.Context, ids []string, since time.Time) (version string, n int, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockTopics); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE analysis.topics t SET status = 'candidate', seen = 0, rested_at = now(), updated_at = now()
			WHERE t.topic_id = ANY($2) AND `+mayRest, since, ids)
		if err != nil {
			return err
		}
		if n = int(tag.RowsAffected()); n == 0 {
			return nil
		}
		version, err = newVersion(ctx, tx, "", "rest")
		return err
	})
	return version, n, err
}

// TopicsListed counts the topics on the list, and those that are off it only
// until enough new texts propose them: resting, or not needed again since an
// earlier list.
func (s *Store) TopicsListed(ctx context.Context) (listed, resting int, err error) {
	err = s.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'active'),
		count(*) FILTER (WHERE status = 'candidate' AND (rested_at IS NOT NULL OR source = $1)) FROM analysis.topics`, PastArchive).Scan(&listed, &resting)
	return listed, resting, err
}
