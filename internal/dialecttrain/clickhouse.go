package dialecttrain

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// CHConfig is the login to the platform's ClickHouse, from the Secret
// clickhouse-ro's keys.
type CHConfig struct {
	Host     string
	Port     int
	Secure   bool
	Database string
	User     string
	Password string
}

// CHConfigFromEnv reads CLICKHOUSE_HOST, CLICKHOUSE_PORT (9000),
// CLICKHOUSE_SECURE (false), CLICKHOUSE_DATABASE (securebrand),
// CLICKHOUSE_USER and CLICKHOUSE_PASSWORD.
func CHConfigFromEnv(getenv func(string) string) (CHConfig, error) {
	c := CHConfig{Host: getenv("CLICKHOUSE_HOST"), Port: 9000, Database: getenv("CLICKHOUSE_DATABASE"),
		User: getenv("CLICKHOUSE_USER"), Password: getenv("CLICKHOUSE_PASSWORD")}
	if c.Host == "" || c.User == "" {
		return c, errors.New("CLICKHOUSE_HOST and CLICKHOUSE_USER are needed (the Secret clickhouse-ro)")
	}
	if v := getenv("CLICKHOUSE_PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p < 1 || p > 65535 {
			return c, fmt.Errorf("CLICKHOUSE_PORT %q isn't a port", v)
		}
		c.Port = p
	}
	if v := getenv("CLICKHOUSE_SECURE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return c, fmt.Errorf("CLICKHOUSE_SECURE %q isn't true or false", v)
		}
		c.Secure = b
	}
	if c.Database == "" {
		c.Database = "securebrand"
	}
	return c, nil
}

// Limits each query sets: within the login's settings profile (at most 2
// threads, 4 GB and 600 s).
const (
	chThreads       = 2
	chMemory        = 4_000_000_000
	chGroupBySpill  = 1_000_000_000
	chExecutionTime = 600
)

// CH reads labels and texts from the platform's ClickHouse: item_analysis
// for the labels, comments and posts for the texts.
type CH struct {
	conn driver.Conn
}

// OpenCH connects and checks the connection.
func OpenCH(ctx context.Context, c CHConfig) (*CH, error) {
	opts := &clickhouse.Options{
		Addr:        []string{net.JoinHostPort(c.Host, strconv.Itoa(c.Port))},
		Auth:        clickhouse.Auth{Database: c.Database, Username: c.User, Password: c.Password},
		DialTimeout: 30 * time.Second,
		// A query sends progress while it works; this only ends a
		// connection that went quiet past the queries' own limit.
		ReadTimeout: (chExecutionTime + 60) * time.Second,
		Compression: &clickhouse.Compression{Method: clickhouse.CompressionLZ4},
		ClientInfo:  clickhouse.ClientInfo{Products: []struct{ Name, Version string }{{Name: "sb-analysis-dialect-train", Version: "1"}}},
	}
	if c.Secure {
		opts.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: c.Host}
	}
	conn, err := clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: %w", err)
	}
	if err := conn.Ping(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("clickhouse: %w", err)
	}
	return &CH{conn: conn}, nil
}

// Close closes the connection.
func (s *CH) Close() error { return s.conn.Close() }

// tables are the kinds' tables.
var tables = map[string]string{"comment": "comments", "post": "posts"}

// columns are those each table must have.
var columns = map[string][]string{
	"item_analysis": {"platform", "id", "version", "event_id", "observed_at", "content_kind", "content_version", "lang", "dialect",
		"refused", "purpose"},
	"comments": {"platform", "id", "version", "observed_at", "text"},
	"posts":    {"platform", "id", "version", "observed_at", "text"},
}

// query gives ctx with the queries' limits, the most rows the query may
// read (0: no limit), a counter of the rows it reads and its external
// tables.
func query(ctx context.Context, limit uint64, read *atomic.Uint64, extra clickhouse.Settings, tabs ...*ext.Table) context.Context {
	set := clickhouse.Settings{
		"max_threads":                        chThreads,
		"max_memory_usage":                   chMemory,
		"max_bytes_before_external_group_by": chGroupBySpill,
		"max_execution_time":                 chExecutionTime,
		"read_overflow_mode":                 "throw",
	}
	if limit > 0 {
		set["max_rows_to_read"] = limit
	}
	for k, v := range extra {
		set[k] = v
	}
	opts := []clickhouse.QueryOption{clickhouse.WithSettings(set)}
	if read != nil {
		opts = append(opts, clickhouse.WithProgress(func(p *clickhouse.Progress) { read.Add(p.Rows) }))
	}
	if len(tabs) > 0 {
		opts = append(opts, clickhouse.WithExternalTable(tabs...))
	}
	return clickhouse.Context(ctx, opts...)
}

// Check makes sure the tables have the columns read.
func (s *CH) Check(ctx context.Context, kinds []string) error {
	need := []string{"item_analysis"}
	for _, k := range kinds {
		t, ok := tables[k]
		if !ok {
			return fmt.Errorf("no table for items of kind %q (comment or post)", k)
		}
		need = append(need, t)
	}
	for _, t := range need {
		rows, err := s.conn.Query(query(ctx, 0, nil, nil), "DESCRIBE TABLE "+t)
		if err != nil {
			return fmt.Errorf("clickhouse: describe %s: %w", t, err)
		}
		have := map[string]bool{}
		n := len(rows.Columns())
		for rows.Next() {
			vals := make([]any, n)
			for i := range vals {
				vals[i] = new(string)
			}
			if err := rows.Scan(vals...); err != nil {
				_ = rows.Close()
				return fmt.Errorf("clickhouse: describe %s: %w", t, err)
			}
			have[*vals[0].(*string)] = true
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("clickhouse: describe %s: %w", t, err)
		}
		_ = rows.Close()
		var missing []string
		for _, c := range columns[t] {
			if !have[c] {
				missing = append(missing, c)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return fmt.Errorf("clickhouse: table %s has no column %s", t, strings.Join(missing, ", "))
		}
	}
	return nil
}

// estimate gives the rows a query would read, from the index alone.
func (s *CH) estimate(ctx context.Context, q string, args ...any) (uint64, error) {
	rows, err := s.conn.Query(query(ctx, 0, nil, nil), "EXPLAIN ESTIMATE "+q, args...)
	if err != nil {
		return 0, fmt.Errorf("clickhouse: estimate: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var total uint64
	for rows.Next() {
		var db, table string
		var parts, n, marks uint64
		if err := rows.Scan(&db, &table, &parts, &n, &marks); err != nil {
			return 0, fmt.Errorf("clickhouse: estimate: %w", err)
		}
		total += n
	}
	return total, rows.Err()
}

const labelsWhere = `FROM item_analysis WHERE observed_at >= ? AND observed_at < ?`

// EstimateLabels gives the rows the labels' read would take.
func (s *CH) EstimateLabels(ctx context.Context, w Window) (uint64, error) {
	return s.estimate(ctx, "SELECT id "+labelsWhere, w.From.UTC(), w.Until.UTC())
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
	rows, err := s.conn.Query(query(ctx, limit, &read, clickhouse.Settings{"optimize_aggregation_in_order": 1}), labelsQuery,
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
	return s.estimate(ctx, "SELECT id"+q, args...)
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
	rows, err := s.conn.Query(query(ctx, limit, &read, nil, tab), "SELECT id, version, text"+q+" AND id IN (SELECT id FROM dialect_ids)", args...)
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
