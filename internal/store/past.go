package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// PastArchive is where past readings come from: the platform's ClickHouse.
const PastArchive = "archive"

// PastReading is a reading of a post or comment from before this database
// began (analysis.past_readings, migration 00072).
type PastReading struct {
	ContentID string
	InputHash []byte
	// Version is its analysis_version where it was copied from.
	Version int64
	Route   string
	Prov    core.Provenance
	Result  core.Result
}

// SavePast keeps past readings, one per item: of two of an item the one with
// the higher version. It gives how many were added or replaced.
func (s *Store) SavePast(ctx context.Context, rs []PastReading) (int64, error) {
	newest := map[string]int{}
	var (
		ids, routes, lanes, providers, models, prompts, taxonomies, schemas []string
		hashes                                                              [][]byte
		versions                                                            []int64
		fallbacks                                                           []bool
		ats                                                                 []time.Time
		results                                                             []string
	)
	for i, r := range rs {
		if j, ok := newest[r.ContentID]; !ok || r.Version > rs[j].Version {
			newest[r.ContentID] = i
		}
	}
	for i := range rs {
		r := &rs[i]
		if newest[r.ContentID] != i {
			continue
		}
		res, err := json.Marshal(r.Result)
		if err != nil {
			return 0, err
		}
		p := r.Prov
		ids, hashes, versions, routes = append(ids, r.ContentID), append(hashes, r.InputHash), append(versions, r.Version), append(routes, r.Route)
		lanes, providers, models = append(lanes, p.Lane), append(providers, p.Provider), append(models, p.Model)
		prompts, taxonomies, schemas = append(prompts, p.PromptVersion), append(taxonomies, p.TaxonomyVersion), append(schemas, p.SchemaVersion)
		fallbacks, ats, results = append(fallbacks, p.Fallback), append(ats, p.AnalyzedAt), append(results, string(res))
	}
	if len(ids) == 0 {
		return 0, nil
	}
	tag, err := s.DB.Exec(ctx, `INSERT INTO analysis.past_readings AS p (content_id, input_hash, source, source_version, route, lane, provider,
			model, prompt_version, taxonomy_version, schema_version, fallback, analyzed_at, result)
		SELECT id, hash, $14, version, route, lane, provider, model, prompt, taxonomy, schema, fallback, at, result::jsonb
		FROM unnest($1::text[], $2::bytea[], $3::bigint[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[], $10::text[],
			$11::boolean[], $12::timestamptz[], $13::text[])
			AS x(id, hash, version, route, lane, provider, model, prompt, taxonomy, schema, fallback, at, result)
		ON CONFLICT (content_id) DO UPDATE SET input_hash = EXCLUDED.input_hash, source = EXCLUDED.source,
			source_version = EXCLUDED.source_version, route = EXCLUDED.route, lane = EXCLUDED.lane, provider = EXCLUDED.provider,
			model = EXCLUDED.model, prompt_version = EXCLUDED.prompt_version, taxonomy_version = EXCLUDED.taxonomy_version,
			schema_version = EXCLUDED.schema_version, fallback = EXCLUDED.fallback, analyzed_at = EXCLUDED.analyzed_at,
			result = EXCLUDED.result, copied_at = now()
		WHERE EXCLUDED.source_version > p.source_version AND p.taken_at IS NULL`,
		ids, hashes, versions, routes, lanes, providers, models, prompts, taxonomies, schemas, fallbacks, ats, results, PastArchive)
	if err != nil {
		return 0, fmt.Errorf("past readings: %w", err)
	}
	return tag.RowsAffected(), nil
}

// PastToday says which past readings are what the AI would be asked for
// today: the version of the questions and of their answers, and the models in
// use. Any other is left alone, and its item is read as if there were none.
type PastToday struct {
	Prompt, Schema string
	Models         []string
}

// pastToday is the SQL for it over past_readings p; $2, $3 and $4 are
// today's versions and models.
const pastToday = `p.prompt_version = $2 AND p.schema_version = $3 AND p.model = ANY($4)`

// PastCount is what the past readings hold for waiting items.
type PastCount struct {
	// Same: the item's past reading is of the same input and today's
	// questions and models. Changed: of another input. Other: of the same
	// input, with other questions or another model. None: there is none.
	Same, Changed, Other, None int
}

// Add adds another count.
func (c *PastCount) Add(o PastCount) {
	c.Same, c.Changed, c.Other, c.None = c.Same+o.Same, c.Changed+o.Changed, c.Other+o.Other, c.None+o.None
}

// pastWaiting are the queue entries q (of an item i) a past reading can
// serve: waiting to be read for the first time, and not on their way to the
// AI. An item analysed here before is read again on purpose (an edit, a
// re-analysis, a stronger or an audit model).
const pastWaiting = `q.route IN ('` + core.RouteComment + `', '` + core.RoutePost + `') AND q.request_id IS NULL
	AND (q.lease_until IS NULL OR q.lease_until < now()) AND i.analyzed_hash IS NULL`

// CountPast counts, of the items ids, those that wait to be read for the
// first time by what the past readings hold for them, for posts and for
// comments.
func (s *Store) CountPast(ctx context.Context, ids []string, today PastToday) (posts, comments PastCount, err error) {
	rows, err := s.DB.Query(ctx, `SELECT split_part(q.content_id, ':', 2) = 'comment',
			count(*) FILTER (WHERE p.input_hash = i.text_hash AND `+pastToday+`), count(*) FILTER (WHERE p.input_hash <> i.text_hash),
			count(*) FILTER (WHERE p.input_hash = i.text_hash AND NOT (`+pastToday+`)), count(*) FILTER (WHERE p.content_id IS NULL)
		FROM unnest($1::text[]) AS v(id)
		JOIN analysis.analysis_queue q ON q.content_id = v.id
		JOIN analysis.content_index i ON i.content_id = q.content_id
		LEFT JOIN analysis.past_readings p ON p.content_id = q.content_id
		WHERE `+pastWaiting+` GROUP BY 1`, ids, today.Prompt, today.Schema, today.Models)
	if err != nil {
		return posts, comments, fmt.Errorf("past readings: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var comment bool
		var c PastCount
		if err := rows.Scan(&comment, &c.Same, &c.Changed, &c.Other, &c.None); err != nil {
			return posts, comments, err
		}
		if comment {
			comments = c
		} else {
			posts = c
		}
	}
	return posts, comments, rows.Err()
}

// PastItem is a waiting item with the past reading of its input. Its queue
// entry is leased.
type PastItem struct {
	Item core.Item
	// QueueRoutes are the routes it waits on: both, for an item whose edit
	// before its first reading moved it to the other one.
	QueueRoutes []string
	Reading     PastReading
}

// ClaimPast leases the queue entries of those of the items ids that have a
// past reading of the same input, with today's questions and models, and wait
// to be read for the first time, so that no request to the AI takes them
// meanwhile, and gives them with it. A lease that isn't used runs out.
func (s *Store) ClaimPast(ctx context.Context, ids []string, today PastToday, lease time.Duration) ([]PastItem, error) {
	rows, err := s.DB.Query(ctx, `
		WITH k AS (
			SELECT q.content_id, q.route FROM unnest($1::text[]) AS v(id)
			JOIN analysis.analysis_queue q ON q.content_id = v.id
			JOIN analysis.content_index i ON i.content_id = q.content_id
			JOIN analysis.past_readings p ON p.content_id = q.content_id AND p.input_hash = i.text_hash
			WHERE `+pastWaiting+` AND `+pastToday+`
			FOR UPDATE OF q SKIP LOCKED),
		u AS (
			UPDATE analysis.analysis_queue q SET lease_until = now() + make_interval(secs => $5)
			FROM k WHERE q.content_id = k.content_id AND q.route = k.route
			RETURNING q.content_id, q.created_at, q.route)
		SELECT u.content_id, u.created_at, u.route, p.input_hash, p.source_version, p.route, p.lane, p.provider, p.model, p.prompt_version,
			p.taxonomy_version, p.schema_version, p.fallback, p.analyzed_at, p.result
		FROM u JOIN analysis.past_readings p ON p.content_id = u.content_id ORDER BY u.content_id`,
		ids, today.Prompt, today.Schema, today.Models, lease.Seconds())
	if err != nil {
		return nil, fmt.Errorf("past readings: %w", err)
	}
	var cs []Claimed
	past := map[string]PastReading{}
	for rows.Next() {
		var c Claimed
		var r PastReading
		var res []byte
		p := &r.Prov
		if err := rows.Scan(&c.Item.ContentID, &c.Item.CreatedAt, &c.Route, &r.InputHash, &r.Version, &r.Route, &p.Lane, &p.Provider, &p.Model,
			&p.PromptVersion, &p.TaxonomyVersion, &p.SchemaVersion, &p.Fallback, &p.AnalyzedAt, &res); err != nil {
			rows.Close()
			return nil, err
		}
		if err := json.Unmarshal(res, &r.Result); err != nil {
			rows.Close()
			return nil, fmt.Errorf("past reading of %s: %w", c.Item.ContentID, err)
		}
		r.ContentID, p.Route = c.Item.ContentID, r.Route
		past[r.ContentID] = r
		cs = append(cs, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(cs) == 0 {
		return nil, err
	}
	if cs, err = s.loadClaimed(ctx, cs); err != nil {
		return nil, err
	}
	var out []PastItem
	for _, c := range cs { // in ID order
		if n := len(out); n > 0 && out[n-1].Item.ContentID == c.Item.ContentID {
			out[n-1].QueueRoutes = append(out[n-1].QueueRoutes, c.Route)
			continue
		}
		out = append(out, PastItem{Item: c.Item, QueueRoutes: []string{c.Route}, Reading: past[c.Item.ContentID]})
	}
	return out, nil
}

// WaitingIDs gives the IDs of up to limit items that wait for the AI, in ID
// order after an ID ("" for the first), to walk through the whole queue.
func (s *Store) WaitingIDs(ctx context.Context, after string, limit int) ([]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT content_id FROM analysis.analysis_queue WHERE content_id > $1 AND route IN ($2, $3)
		ORDER BY content_id LIMIT $4`, after, core.RouteComment, core.RoutePost, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// TopicMoves gives the topics that are no longer on the list: a merged one's
// ID with the topic it went into, a rejected one's with "". A topic this
// database never had isn't among them.
func (s *Store) TopicMoves(ctx context.Context) (map[string]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT topic_id, coalesce(merged_into, '') FROM analysis.topics WHERE status IN ($1, $2)`, TopicMerged, TopicRejected)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	var id, into string
	_, err = pgx.ForEachRow(rows, []any{&id, &into}, func() error {
		out[id] = into
		return nil
	})
	return out, err
}

// TopicIDs gives the ID of every topic this database has, on the list or not.
func (s *Store) TopicIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.DB.Query(ctx, `SELECT topic_id FROM analysis.topics`)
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

// PastTotals is how many past readings are held, and how many were taken.
type PastTotals struct {
	Platform        string // the ID's code: fb, ig, tt, yt
	Kind            string // post or comment
	Readings, Taken int64
}

// PastReport counts the past readings by platform and kind, and says how
// much disk they take. It reads the whole table.
func (s *Store) PastReport(ctx context.Context) (totals []PastTotals, bytes int64, err error) {
	rows, err := s.DB.Query(ctx, `SELECT split_part(content_id, ':', 1),
			CASE WHEN split_part(content_id, ':', 2) = 'comment' THEN 'comment' ELSE 'post' END, count(*), count(taken_at)
		FROM analysis.past_readings GROUP BY 1, 2 ORDER BY 1, 2`)
	if err != nil {
		return nil, 0, fmt.Errorf("past readings: %w", err)
	}
	if totals, err = pgx.CollectRows(rows, pgx.RowToStructByPos[PastTotals]); err != nil {
		return nil, 0, fmt.Errorf("past readings: %w", err)
	}
	err = s.DB.QueryRow(ctx, `SELECT pg_total_relation_size('analysis.past_readings')`).Scan(&bytes)
	return totals, bytes, err
}
