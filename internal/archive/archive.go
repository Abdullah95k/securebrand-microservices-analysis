// Package archive reads the platform's ClickHouse, which holds every
// collected item and every reading, with analysis's own read-only login
// (the Secret clickhouse-ro): at most 2 threads, 4 GB and 600 seconds a
// query, and 18 million rows an hour.
package archive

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

// Config is the login to the platform's ClickHouse, from the Secret
// clickhouse-ro's keys.
type Config struct {
	Host     string
	Port     int
	Secure   bool
	Database string
	User     string
	Password string
}

// ConfigFromEnv reads CLICKHOUSE_HOST, CLICKHOUSE_PORT (9000),
// CLICKHOUSE_SECURE (false), CLICKHOUSE_DATABASE (securebrand),
// CLICKHOUSE_USER and CLICKHOUSE_PASSWORD.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	c := Config{Host: getenv("CLICKHOUSE_HOST"), Port: 9000, Database: getenv("CLICKHOUSE_DATABASE"),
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

// DB is an open connection.
type DB struct {
	Conn driver.Conn
}

// Open connects and checks the connection. product names the reader in the
// server's query log.
func Open(ctx context.Context, c Config, product string) (*DB, error) {
	opts := &clickhouse.Options{
		Addr:        []string{net.JoinHostPort(c.Host, strconv.Itoa(c.Port))},
		Auth:        clickhouse.Auth{Database: c.Database, Username: c.User, Password: c.Password},
		DialTimeout: 30 * time.Second,
		// A query sends progress while it works; this only ends a
		// connection that went quiet past the queries' own limit.
		ReadTimeout: (chExecutionTime + 60) * time.Second,
		Compression: &clickhouse.Compression{Method: clickhouse.CompressionLZ4},
		ClientInfo:  clickhouse.ClientInfo{Products: []struct{ Name, Version string }{{Name: product, Version: "1"}}},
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
	return &DB{Conn: conn}, nil
}

// Close closes the connection.
func (d *DB) Close() error { return d.Conn.Close() }

// Query gives ctx with the queries' limits, the most rows the query may
// read (0: no limit), a counter of the rows it reads and its external
// tables.
func Query(ctx context.Context, limit uint64, read *atomic.Uint64, extra clickhouse.Settings, tabs ...*ext.Table) context.Context {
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

// Check makes sure each table has the columns read.
func (d *DB) Check(ctx context.Context, columns map[string][]string) error {
	tables := make([]string, 0, len(columns))
	for t := range columns {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	for _, t := range tables {
		rows, err := d.Conn.Query(Query(ctx, 0, nil, nil), "DESCRIBE TABLE "+t)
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

// Estimate gives the rows a query would read, from the index alone.
func (d *DB) Estimate(ctx context.Context, q string, args ...any) (uint64, error) {
	rows, err := d.Conn.Query(Query(ctx, 0, nil, nil), "EXPLAIN ESTIMATE "+q, args...)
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
