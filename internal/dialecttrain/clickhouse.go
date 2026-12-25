package dialecttrain

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
)

// CH reads labels and texts from the platform's ClickHouse: item_analysis
// for the labels, comments and posts for the texts.
type CH struct {
	*archive.DB
}

// OpenCH connects and checks the connection.
func OpenCH(ctx context.Context, c archive.Config) (*CH, error) {
	db, err := archive.Open(ctx, c, "sb-analysis-dialect-train")
	if err != nil {
		return nil, err
	}
	return &CH{DB: db}, nil
}

// tables are the kinds' tables.
var tables = map[string]string{"comment": "comments", "post": "posts"}

// columns are those each table must have.
var columns = map[string][]string{
	"item_analysis": {"platform", "id", "version", "event_id", "observed_at", "content_kind", "content_version", "lang", "dialect",
		"refused", "purpose"},
	"comments": {"platform", "id", "version", "observed_at", "text"},
	"posts":    {"platform", "id", "version", "observed_at", "text"},
}

// Check makes sure the tables have the columns read.
func (s *CH) Check(ctx context.Context, kinds []string) error {
	need := map[string][]string{"item_analysis": columns["item_analysis"]}
	for _, k := range kinds {
		t, ok := tables[k]
		if !ok {
			return fmt.Errorf("no table for items of kind %q (comment or post)", k)
		}
		need[t] = columns[t]
	}
	return s.DB.Check(ctx, need)
}

const labelsWhere = `FROM item_analysis WHERE observed_at >= ? AND observed_at < ?`

// EstimateLabels gives the rows the labels' read would take.
func (s *CH) EstimateLabels(ctx context.Context, w Window) (uint64, error) {
	return s.Estimate(ctx, "SELECT id "+labelsWhere, w.From.UTC(), w.Until.UTC())
}

// labelsQuery takes each item's latest analysis in the window (by version,
// then event), audits left out as the platform's view does, and keeps the
// items the AI found Arabic of a known dialect. Grouped in the table's own
// order, so the server needn't hold every item at once.
const labelsQuery = `SELECT platform, id, c.1, c.3, c.4, toStartOfMonth(c.5)
FROM (
	SELECT platform, id,
		argMaxIf(tuple(content_kind, lang, dialect, content_version, observed_at, refused), (version, event_id), purpose != 'audit') AS c,
		countIf(purpose != 'audit') AS n
	` + labelsWhere + `
	GROUP BY platform, id
)
WHERE n > 0 AND NOT c.6 AND c.1 IN (?) AND c.2 = 'ar' AND c.3 IN (?)`

// Labels reads the labelled items.
func (s *CH) Labels(ctx context.Context, w Window, kinds []string, limit uint64, fn func(Label)) (uint64, error) {
	var read atomic.Uint64
	rows, err := s.Conn.Query(archive.Query(ctx, limit, &read, clickhouse.Settings{"optimize_aggregation_in_order": 1}), labelsQuery,
		w.From.UTC(), w.Until.UTC(), kinds, AIDialects)
	if err != nil {
		return read.Load(), fmt.Errorf("clickhouse: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var l Label
		if err := rows.Scan(&l.Platform, &l.ID, &l.Kind, &l.Dialect, &l.ContentVersion, &l.Month); err != nil {
			return read.Load(), fmt.Errorf("clickhouse: %w", err)
		}
		fn(l)
	}
	if err := rows.Err(); err != nil {
		return read.Load(), fmt.Errorf("clickhouse: %w", err)
	}
	return read.Load(), nil
}

func textsWhere(p Pass) (string, []any) {
	q := ` FROM ` + tables[p.Kind] + ` WHERE observed_at >= ? AND observed_at < ?`
	args := []any{p.Month.UTC(), p.Month.AddDate(0, 1, 0).UTC()}
	if p.Platform != "" {
		q += ` AND platform = ?`
		args = append(args, p.Platform)
	}
	return q, args
}

// EstimateTexts gives the rows one read of texts would take.
func (s *CH) EstimateTexts(ctx context.Context, p Pass) (uint64, error) {
	if _, ok := tables[p.Kind]; !ok {
		return 0, fmt.Errorf("no table for items of kind %q", p.Kind)
	}
	q, args := textsWhere(p)
	return s.Estimate(ctx, "SELECT id"+q, args...)
}

// Texts reads the texts of the items ids observed in the pass's month. The
// IDs go with the query as an external table, so the query reads the month
// once, whatever the number of IDs.
func (s *CH) Texts(ctx context.Context, p Pass, ids []string, limit uint64, fn func(Text)) (uint64, error) {
	if _, ok := tables[p.Kind]; !ok || p.Platform == "" {
		return 0, fmt.Errorf("a read of texts needs a kind (comment or post) and a platform")
	}
	tab, err := ext.NewTable("dialect_ids", ext.Column("id", "String"))
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := tab.Append(id); err != nil {
			return 0, err
		}
	}
	q, args := textsWhere(p)
	var read atomic.Uint64
	rows, err := s.Conn.Query(archive.Query(ctx, limit, &read, nil, tab), "SELECT id, version, text"+q+" AND id IN (SELECT id FROM dialect_ids)", args...)
	if err != nil {
		return read.Load(), fmt.Errorf("clickhouse: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var t Text
		if err := rows.Scan(&t.ID, &t.Version, &t.Text); err != nil {
			return read.Load(), fmt.Errorf("clickhouse: %w", err)
		}
		fn(t)
	}
	if err := rows.Err(); err != nil {
		return read.Load(), fmt.Errorf("clickhouse: %w", err)
	}
	return read.Load(), nil
}
