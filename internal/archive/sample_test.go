package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// The tables as the platform has them, with only the columns read here
// (platform/clickhouse/migrations in the platform's repository).
var schema = []string{
	`CREATE TABLE %[1]s.item_analysis (event_id String, platform LowCardinality(String), kind LowCardinality(String), id String,
		observed_at DateTime64(6, 'UTC'), version Int64, content_kind LowCardinality(String), account_id String, account_name String,
		post_id String, entity_ids Array(String), entity_types Array(LowCardinality(String)), entities String, refused Bool,
		purpose LowCardinality(String), lang LowCardinality(String), dialect LowCardinality(String), script LowCardinality(String), code_switch Bool,
		sentiment_label LowCardinality(String), sentiment_score Nullable(Float32), sentiment_confidence Nullable(Float32),
		sentiment_calibrated_confidence Nullable(Float32), topics Array(String), keywords Array(String), intent LowCardinality(String),
		emotion LowCardinality(String), toxicity_level LowCardinality(String), toxicity_hate Nullable(Bool), toxicity_threat Nullable(Bool),
		toxicity_harassment Nullable(Bool), spam Bool, sarcasm Bool, urgent Bool, private_person_mentions Int32, ad_type LowCardinality(String),
		legal Array(LowCardinality(String)), matched_entity_ids Array(String), provider LowCardinality(String), model LowCardinality(String),
		prompt_version LowCardinality(String), taxonomy_version LowCardinality(String), schema_version LowCardinality(String),
		route LowCardinality(String), lane LowCardinality(String), analyzed_at Nullable(DateTime64(6, 'UTC')), input_hash String, fallback Bool)
	ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(observed_at) ORDER BY (platform, id, version, event_id)`,
	`CREATE TABLE %[1]s.topic_updates (event_id String, platform LowCardinality(String), kind LowCardinality(String), id String,
		observed_at DateTime64(6, 'UTC'), version Int64, parent_id String, name_en String, name_ar String, topic_status LowCardinality(String),
		merged_into String, taxonomy_version LowCardinality(String), updated_at Nullable(DateTime64(6, 'UTC')))
	ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(observed_at) ORDER BY (platform, id, version, event_id)`,
	`CREATE TABLE %[1]s.comments (event_id String, platform LowCardinality(String), kind LowCardinality(String), id String,
		observed_at DateTime64(6, 'UTC'), version Int64, post_id String, text String)
	ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(observed_at) ORDER BY (platform, id, version, event_id)`,
	`CREATE TABLE %[1]s.posts (event_id String, platform LowCardinality(String), kind LowCardinality(String), id String,
		observed_at DateTime64(6, 'UTC'), version Int64, title String, text String, description String, account_display_name String)
	ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(observed_at) ORDER BY (platform, id, version, event_id)`,
}

// testDB gives a database with the platform's tables and a connection with
// a login made as analysis_ro is, or skips without SB_TEST_CH_ADDR.
func testDB(t *testing.T) (admin func(q string, args ...any), db *DB) {
	t.Helper()
	addr := os.Getenv("SB_TEST_CH_ADDR")
	if addr == "" {
		t.Skip("SB_TEST_CH_ADDR not set")
	}
	user, pass := os.Getenv("SB_TEST_CH_USER"), os.Getenv("SB_TEST_CH_PASSWORD")
	if user == "" {
		user, pass = "analysis", "analysis"
	}
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e9)
	name, ro := "archive_test_"+suffix, "archive_ro_"+suffix
	var conn driver.Conn
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Username: user, Password: pass}})
	if err != nil {
		t.Fatal(err)
	}
	admin = func(q string, args ...any) {
		t.Helper()
		if err := conn.Exec(ctx, strings.ReplaceAll(q, "%[1]s", name), args...); err != nil {
			t.Fatalf("%.80s: %v", q, err)
		}
	}
	admin("CREATE DATABASE %[1]s")
	for _, s := range schema {
		admin(s)
	}
	admin("CREATE USER " + ro + " IDENTIFIED WITH sha256_password BY 'ro-pass'")
	admin("GRANT SELECT ON %[1]s.* TO " + ro)
	admin("CREATE SETTINGS PROFILE " + ro + "_profile SETTINGS readonly = 2, max_threads = 2 MIN 1 MAX 2, max_memory_usage = 4000000000 MIN 1 MAX 4000000000, max_execution_time = 600 MIN 1 MAX 600 TO " + ro)
	admin("CREATE QUOTA " + ro + "_quota FOR INTERVAL 1 hour MAX read_rows = 18000000 TO " + ro)
	t.Cleanup(func() {
		for _, q := range []string{"DROP DATABASE IF EXISTS " + name, "DROP USER IF EXISTS " + ro,
			"DROP SETTINGS PROFILE IF EXISTS " + ro + "_profile", "DROP QUOTA IF EXISTS " + ro + "_quota"} {
			_ = conn.Exec(ctx, q)
		}
		_ = conn.Close()
	})
	host, port, _ := strings.Cut(addr, ":")
	var p int
	_, _ = fmt.Sscan(port, &p)
	db, err = Open(ctx, Config{Host: host, Port: p, Database: name, User: ro, Password: "ro-pass"}, "sb-analysis-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return admin, db
}

var november = Window{From: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), Until: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}

func TestComments(t *testing.T) {
	admin, db := testDB(t)
	ctx := context.Background()
	if s, err := db.Comments(ctx, november, 10, 1000, func(string) { t.Error("a comment of an empty table") }); err != nil || s.Comments != 0 {
		t.Fatalf("empty: %+v %v", s, err)
	}
	// A million comments over 12 days, one in 50 with the word, one in 10
	// seen twice, one in 20 without text; and December, not asked for.
	admin(`INSERT INTO %[1]s.comments SELECT toString(number), ['facebook', 'tiktok'][1 + number % 2], 'comment', hex(sipHash64(number)),
		toDateTime64('2026-11-05 00:00:00', 6, 'UTC') + number, 1, '', multiIf(number % 20 = 0, '', number % 50 = 1, 'old word', 'plain')
		FROM numbers(1000000)`)
	admin(`INSERT INTO %[1]s.comments SELECT concat('b', toString(number)), ['facebook', 'tiktok'][1 + number % 2], 'comment', hex(sipHash64(number)),
		toDateTime64('2026-11-28 00:00:00', 6, 'UTC'), 2, '', if(number % 50 = 1, 'new word', 'plain') FROM numbers(1000000) WHERE number % 10 = 1`)
	admin(`INSERT INTO %[1]s.comments SELECT concat('d', toString(number)), 'facebook', 'comment', concat('d', toString(number)),
		toDateTime64('2026-12-05 00:00:00', 6, 'UTC'), 1, '', 'december' FROM numbers(300000)`)
	admin("OPTIMIZE TABLE %[1]s.comments FINAL")

	count := func(w Window, oneIn, rows uint64) (CommentSample, map[string]int) {
		t.Helper()
		got := map[string]int{}
		s, err := db.Comments(ctx, w, oneIn, rows, func(text string) { got[text]++ })
		if err != nil {
			t.Fatal(err)
		}
		return s, got
	}
	near := func(what string, got, want, off float64) {
		t.Helper()
		if got < want*(1-off) || got > want*(1+off) {
			t.Errorf("%s: %.0f, want about %.0f", what, got, want)
		}
	}
	s, got := count(november, 100, 400_000)
	near("sample", float64(s.Comments), 9_500, 0.06)
	near("of", float64(s.Of), 950_000, 0.06)
	near("with the word", float64(got["new word"]), 200, 0.25)
	if s.Rows > 400_000 || s.Rows < 200_000 || s.Days != 13 || got["december"] > 0 || got[""] > 0 || got["old word"] > 1 {
		t.Errorf("%+v, %d kinds of text, old %d", s, len(got), got["old word"])
	}
	// Everything, and part of a month: what it holds is known all the same.
	if s, got = count(november, 1, 2_000_000); s.Comments != 950_000 || s.Of != 950_000 || got["new word"] != 20_000 || got["old word"] != 0 {
		t.Errorf("all: %+v %v", s, got)
	}
	half := Window{From: november.From, Until: time.Date(2026, 11, 10, 18, 53, 20, 0, time.UTC)}
	s, _ = count(half, 20, 500_000)
	near("half of", float64(s.Of), 475_000, 0.06)

	if _, err := db.Comments(ctx, november, 2, 100_000, func(string) { t.Fatal("read past the limit") }); !errors.Is(err, ErrTooManyRows) {
		t.Errorf("too many rows: %v", err)
	}
}

func TestNames(t *testing.T) {
	admin, db := testDB(t)
	ctx := context.Background()
	types := []string{"brand", "product"}
	at := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	type ent map[string]any
	reading := func(platform, id, kind, page, post, purpose string, version int64, when time.Time, refused bool, ents ...ent) {
		t.Helper()
		ids, ts := []string{}, []string{}
		for _, e := range ents {
			id, _ := e["entity_id"].(string)
			ids, ts = append(ids, id), append(ts, e["type"].(string))
		}
		list := ""
		if len(ents) > 0 {
			b, _ := json.Marshal(ents)
			list = string(b)
		}
		admin(`INSERT INTO %[1]s.item_analysis (event_id, platform, kind, id, observed_at, version, content_kind, account_name, post_id,
			entity_ids, entity_types, entities, refused, purpose) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("%s-%d-%s", id, version, purpose), platform, kind, id, when, version, kind, page, post, ids, ts, list, refused, purpose)
	}
	open := func(name, typ string) ent { return ent{"name": name, "type": typ, "origin": "text"} }
	// Without its own page's name, the post's is taken; the newest reading
	// counts, an audit never.
	reading("facebook", "c1", "comment", "", "p1", "", 1, at, false, open("Old", "brand"))
	reading("facebook", "c1", "comment", "", "p1", "", 2, at, false, open("Reef", "brand"),
		ent{"name": "Known", "type": "brand", "origin": "text", "entity_id": "known"}, open("Baghdad", "place"),
		ent{"name": "Seen", "type": "brand", "origin": "image"})
	reading("facebook", "c1", "comment", "", "p1", "audit", 3, at, false, open("Audit", "brand"))
	reading("facebook", "p2", "post", "The page", "", "", 1, at, false, open("Phone", "product"))
	reading("tiktok", "c1", "comment", "", "p1", "", 1, at, false, open("Other", "brand")) // the same ID elsewhere
	reading("facebook", "c2", "comment", "", "p1", "", 1, at, false)
	reading("facebook", "c3", "comment", "", "p1", "", 1, at, true, open("Refused", "brand"))
	reading("facebook", "c4", "comment", "", "p1", "", 1, at, false, open("No text", "brand"))
	reading("facebook", "c5", "comment", "", "p1", "", 1, at.AddDate(0, 1, 0), false, open("December", "brand"))
	text := func(table, cols, platform, id string, version int64, vals ...any) {
		t.Helper()
		q := "INSERT INTO %[1]s." + table + " (event_id, platform, kind, id, observed_at, version, " + cols + ") VALUES (?, ?, ?, ?, ?, ?" +
			strings.Repeat(", ?", len(vals)) + ")"
		admin(q, append([]any{fmt.Sprintf("%s-%d", id, version), platform, "x", id, at, version}, vals...)...)
	}
	text("comments", "text", "facebook", "c1", 1, "about Reef")
	text("comments", "text", "facebook", "c1", 2, "") // a later record without the text
	text("comments", "text", "tiktok", "c1", 1, "elsewhere")
	text("posts", "title, text, description, account_display_name", "facebook", "p1", 1, "", "the post above", "", "Page one")
	text("posts", "title, text, description, account_display_name", "facebook", "p2", 1, "A title", "", "a description", "Not this")

	var got []Name
	s, err := db.Names(ctx, november, types, 1, 1_000_000, func(n Name) { got = append(got, n) })
	if err != nil {
		t.Fatal(err)
	}
	want := map[Name]bool{
		{Type: "brand", Name: "Reef", Text: "about Reef", Page: "Page one", Post: "the post above"}: true,
		{Type: "product", Name: "Phone", Text: "A title\n\na description", Page: "The page"}:        true,
		{Type: "brand", Name: "Other", Text: "elsewhere"}:                                           true,
	}
	for _, n := range got {
		if !want[n] {
			t.Errorf("not wanted: %+v", n)
		}
		delete(want, n)
	}
	if len(want) > 0 || s.Readings != 6 || s.NoText != 1 || s.Rows == 0 {
		t.Errorf("missing %+v; %+v", want, s)
	}
	if _, err := db.Names(ctx, november, types, 1, 3, func(Name) { t.Error("read past the limit") }); !errors.Is(err, ErrTooManyRows) {
		t.Errorf("too many rows: %v", err)
	}
	if _, err := db.Names(ctx, november, types, 1, 14, func(Name) {}); !errors.Is(err, ErrTooManyRows) {
		t.Errorf("too many rows for the texts: %v", err)
	}
}
