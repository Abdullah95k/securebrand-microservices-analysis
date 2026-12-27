package archive

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Reading is one reading of a post or comment, as the platform's writer
// stored it from analysis.result.v1.
type Reading struct {
	ContentID string
	// Version is its analysis_version: of an item's readings the highest
	// counts.
	Version   int64
	Audit     bool
	InputHash []byte
	Route     string
	Prov      core.Provenance
	Result    core.Result
	// EntityIDs are those it names or that matched its text.
	EntityIDs []string
}

// readingsColumns are those Readings reads.
var readingsColumns = map[string][]string{"item_analysis": {"platform", "id", "version", "event_id", "observed_at", "lang", "dialect", "script",
	"code_switch", "sentiment_label", "sentiment_score", "sentiment_confidence", "sentiment_calibrated_confidence", "entity_ids", "entities",
	"topics", "keywords", "intent", "emotion", "toxicity_level", "toxicity_hate", "toxicity_threat", "toxicity_harassment", "spam", "sarcasm",
	"urgent", "private_person_mentions", "refused", "ad_type", "legal", "matched_entity_ids", "provider", "model", "prompt_version",
	"taxonomy_version", "schema_version", "route", "lane", "analyzed_at", "input_hash", "purpose", "fallback"}}

// archivedEntity is a contract EntityMention as the writer keeps it (JSON
// with the contract's field names; a zero value is left out).
type archivedEntity struct {
	EntityID   string  `json:"entity_id"`
	Name       string  `json:"name"`
	Type       string  `json:"type"`
	Aspect     string  `json:"aspect"`
	Origin     string  `json:"origin"`
	MatchedBy  string  `json:"matched_by"`
	MatchScore float64 `json:"match_score"`
	Sentiment  struct {
		Label      string  `json:"label"`
		Score      float64 `json:"score"`
		Confidence float64 `json:"confidence"`
	} `json:"sentiment"`
}

// Allowance says how many rows may still be read in ClickHouse
// (dialecttrain.Budget): Reserve waits until about est rows fit, and gives
// the most the read may take.
type Allowance interface {
	Reserve(ctx context.Context, est uint64) (uint64, error)
	Spend(rows uint64)
}

// Readings gives fn every reading made in the window, a month and a platform
// at a time, in steps of about step rows in the table's own order (by ID).
// The steps' ends come from the table's index, so each reads little more
// than it gives. All rows of an item in a month are in one step.
func (d *DB) Readings(ctx context.Context, w Window, step uint64, a Allowance, fn func([]Reading) error) error {
	if err := d.Check(ctx, readingsColumns); err != nil {
		return err
	}
	for m := time.Date(w.From.UTC().Year(), w.From.UTC().Month(), 1, 0, 0, 0, 0, time.UTC); m.Before(w.Until); m = m.AddDate(0, 1, 0) {
		platform := ""
		for {
			next, ok, err := d.nextPlatform(ctx, month(m), platform, a)
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			platform = next
			ends, err := d.readingsSteps(ctx, month(m), platform, step)
			if err != nil {
				return err
			}
			after := ""
			for _, end := range append(ends, "") { // the last step has no end
				rs, err := d.readingsStep(ctx, w, month(m), platform, after, end, a)
				if err != nil {
					return err
				}
				if len(rs) > 0 {
					if err := fn(rs); err != nil {
						return err
					}
				}
				after = end
			}
		}
	}
	return nil
}

// nextPlatform is the first platform after one with a reading in the month.
func (d *DB) nextPlatform(ctx context.Context, month uint32, after string, a Allowance) (string, bool, error) {
	var used atomic.Uint64
	rows, err := d.Conn.Query(d.Query(ctx, 0, &used, clickhouse.Settings{"max_block_size": 8192, "read_in_order_use_buffering": 0}),
		`SELECT toString(platform) FROM item_analysis WHERE toYYYYMM(observed_at) = ? AND platform > ? ORDER BY platform LIMIT 1`, month, after)
	if err != nil {
		return "", false, fmt.Errorf("clickhouse: readings: %w", err)
	}
	defer func() { a.Spend(used.Load()) }()
	defer func() { _ = rows.Close() }()
	var p string
	ok := rows.Next()
	if ok {
		if err := rows.Scan(&p); err != nil {
			return "", false, fmt.Errorf("clickhouse: readings: %w", err)
		}
	}
	return p, ok, rows.Err()
}

// readingsSteps cuts a month's readings of a platform into steps of about
// step rows, from the primary index alone, and gives the ID each but the last
// ends with.
func (d *DB) readingsSteps(ctx context.Context, month uint32, platform string, step uint64) ([]string, error) {
	rows, err := d.Conn.Query(d.Query(ctx, 0, nil, nil), `SELECT id, toUInt64(rows_in_granule) FROM mergeTreeIndex(currentDatabase(), 'item_analysis')
		WHERE startsWith(part_name, ?) AND platform = ? ORDER BY id`, fmt.Sprintf("%d_", month), platform)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: readings: the index: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ends []string
	var n uint64
	for rows.Next() {
		var id string
		var granule uint64
		if err := rows.Scan(&id, &granule); err != nil {
			return nil, fmt.Errorf("clickhouse: readings: the index: %w", err)
		}
		if n >= step && id != "" && (len(ends) == 0 || ends[len(ends)-1] < id) {
			ends, n = append(ends, id), 0
		}
		n += granule
	}
	return ends, rows.Err()
}

// readingsStep reads the readings of the IDs after one, up to and with
// another ("": to the end).
func (d *DB) readingsStep(ctx context.Context, w Window, month uint32, platform, after, end string, a Allowance) (out []Reading, err error) {
	const from = ` FROM item_analysis WHERE toYYYYMM(observed_at) = ? AND platform = ? AND id > ?`
	where, args := from, []any{month, platform, after}
	if end != "" {
		where, args = from+` AND id <= ?`, append(args, end)
	}
	est, err := d.Estimate(ctx, `SELECT count(entities)`+where, args...)
	if err != nil {
		return nil, err
	}
	limit, err := a.Reserve(ctx, est)
	if err != nil {
		return nil, err
	}
	var used atomic.Uint64
	defer func() { a.Spend(used.Load()) }()
	rows, err := d.Conn.Query(d.Query(ctx, limit, &used, nil), `SELECT id, version, toString(purpose), input_hash, toString(route), toString(lane),
			toString(provider), toString(model), toString(prompt_version), toString(taxonomy_version), toString(schema_version), fallback,
			assumeNotNull(coalesce(analyzed_at, observed_at)), toString(lang), toString(dialect), toString(script), code_switch,
			toString(sentiment_label), toFloat64(coalesce(sentiment_score, 0)), toFloat64(coalesce(sentiment_confidence, 0)),
			toFloat64(coalesce(sentiment_calibrated_confidence, 0)), entities, arrayMap(x -> toString(x), topics), arrayMap(x -> toString(x), keywords),
			toString(intent), toString(emotion), toString(toxicity_level), coalesce(toxicity_hate, false), coalesce(toxicity_threat, false),
			coalesce(toxicity_harassment, false), spam, sarcasm, urgent, toInt32(private_person_mentions), refused, toString(ad_type),
			arrayMap(x -> toString(x), legal), arrayMap(x -> toString(x), arrayConcat(entity_ids, matched_entity_ids)),
			observed_at >= ? AND observed_at < ?`+where, append([]any{w.From.UTC(), w.Until.UTC()}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: readings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			r             Reading
			purpose, hash string
			entities      string
			mentions      int32
			inWindow      bool
		)
		x, p := &r.Result, &r.Prov
		if err := rows.Scan(&r.ContentID, &r.Version, &purpose, &hash, &r.Route, &p.Lane, &p.Provider, &p.Model, &p.PromptVersion,
			&p.TaxonomyVersion, &p.SchemaVersion, &p.Fallback, &p.AnalyzedAt, &x.Lang, &x.Dialect, &x.Script, &x.CodeSwitch, &x.Sentiment,
			&x.Score, &x.Confidence, &x.CalibratedConfidence, &entities, &x.Topics, &x.Keywords, &x.Intent, &x.Emotion, &x.Toxicity,
			&x.Hate, &x.Threat, &x.Harassment, &x.Spam, &x.Sarcasm, &x.Urgent, &mentions, &x.Refused, &x.AdType, &x.Legal,
			&r.EntityIDs, &inWindow); err != nil {
			return nil, fmt.Errorf("clickhouse: readings: %w", err)
		}
		if !inWindow {
			continue
		}
		r.Audit = purpose == "audit"
		x.PrivatePersonMentions = int(mentions)
		if r.InputHash, err = hex.DecodeString(hash); err != nil {
			r.InputHash = nil // no hash to compare: the caller leaves it out
		}
		if x.Entities, err = entitiesOf(entities); err != nil {
			return nil, fmt.Errorf("clickhouse: readings: the entities of a reading: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("clickhouse: readings: %w", err)
	}
	return out, nil
}

func entitiesOf(s string) ([]core.Entity, error) {
	if s == "" {
		return nil, nil
	}
	var in []archivedEntity
	if err := json.Unmarshal([]byte(s), &in); err != nil {
		return nil, err
	}
	out := make([]core.Entity, 0, len(in))
	for _, e := range in {
		x := core.Entity{ID: e.EntityID, Name: e.Name, Type: e.Type, Sentiment: e.Sentiment.Label, Score: e.Sentiment.Score, Aspect: e.Aspect,
			Origin: e.Origin}
		if e.MatchedBy == "ai" { // the model's own confidence (contracts v1.4.0); not published before
			x.Confidence = e.MatchScore
		}
		out = append(out, x)
	}
	return out, nil
}
