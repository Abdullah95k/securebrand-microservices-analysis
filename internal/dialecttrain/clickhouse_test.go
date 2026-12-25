package dialecttrain

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
)

// The tables as the platform has them, with only the columns read here
// (platform/clickhouse/migrations in the platform's repository).
var chSchema = []string{
	`CREATE TABLE %[1]s.item_analysis (event_id String, platform LowCardinality(String), kind LowCardinality(String), id String,
		observed_at DateTime64(6, 'UTC'), version Int64, content_kind LowCardinality(String), content_version Int64,
		lang LowCardinality(String), dialect LowCardinality(String), refused Bool, analysis_version UInt32, purpose LowCardinality(String))
	ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(observed_at) ORDER BY (platform, id, version, event_id)`,
	`CREATE TABLE %[1]s.comments (event_id String, platform LowCardinality(String), kind LowCardinality(String), id String,
		observed_at DateTime64(6, 'UTC'), version Int64, post_id String, text String)
	ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(observed_at) ORDER BY (platform, id, version, event_id)`,
	`CREATE TABLE %[1]s.posts (event_id String, platform LowCardinality(String), kind LowCardinality(String), id String,
		observed_at DateTime64(6, 'UTC'), version Int64, text String)
	ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(observed_at) ORDER BY (platform, id, version, event_id)`,
}

type analysisRow struct {
	platform, id, kind, lang, dialect, purpose string
	at                                         time.Time
	version, contentVersion                    int64
	refused                                    bool
}

type textRow struct {
	platform, id, text string
	at                 time.Time
	version            int64
}

// testCH gives a ClickHouse database with the platform's tables and a login
// made as analysis_ro is (readonly 2, the same caps and an hourly quota of
// rows read), or skips without SB_TEST_CH_ADDR.
func testCH(t *testing.T) (admin driver.Conn, db string, ro archive.Config) {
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
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Username: user, Password: pass}})
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e9)
	db = "dialect_test_" + suffix
	ru := "dialect_ro_" + suffix
	stmts := []string{"CREATE DATABASE " + db}
	for _, s := range chSchema {
		stmts = append(stmts, fmt.Sprintf(s, db))
	}
	stmts = append(stmts,
		"CREATE USER "+ru+" IDENTIFIED WITH sha256_password BY 'ro-pass'",
		"GRANT SELECT ON "+db+".* TO "+ru,
		"CREATE SETTINGS PROFILE "+ru+"_profile SETTINGS readonly = 2, max_threads = 2 MAX 2, max_memory_usage = 4000000000 MAX 4000000000, max_execution_time = 600 MAX 600 TO "+ru,
		"CREATE QUOTA "+ru+"_quota FOR INTERVAL 1 hour MAX read_rows = 100000000 TO "+ru)
	for _, s := range stmts {
		if err := admin.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	t.Cleanup(func() {
		for _, s := range []string{"DROP DATABASE IF EXISTS " + db, "DROP USER IF EXISTS " + ru, "DROP SETTINGS PROFILE IF EXISTS " + ru + "_profile",
			"DROP QUOTA IF EXISTS " + ru + "_quota"} {
			_ = admin.Exec(context.Background(), s)
		}
		_ = admin.Close()
	})
	host, port, _ := strings.Cut(addr, ":")
	var p int
	_, _ = fmt.Sscan(port, &p)
	return admin, db, archive.Config{Host: host, Port: p, Database: db, User: ru, Password: "ro-pass"}
}

func insertAnalyses(t *testing.T, admin driver.Conn, db string, rows []analysisRow) {
	t.Helper()
	ctx := context.Background()
	b, err := admin.PrepareBatch(ctx, "INSERT INTO "+db+".item_analysis (event_id, platform, kind, id, observed_at, version, content_kind, content_version, lang, dialect, refused, analysis_version, purpose)")
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range rows {
		kind := strings.Split(r.id, ":")[1]
		if err := b.Append(fmt.Sprintf("e%d", i), r.platform, kind, r.id, r.at, r.version, r.kind, r.contentVersion, r.lang, r.dialect,
			r.refused, uint32(r.version), r.purpose); err != nil { // #nosec G115 -- small test versions
			t.Fatal(err)
		}
	}
	if err := b.Send(); err != nil {
		t.Fatal(err)
	}
}

func insertTexts(t *testing.T, admin driver.Conn, db, table string, rows []textRow) {
	t.Helper()
	ctx := context.Background()
	b, err := admin.PrepareBatch(ctx, "INSERT INTO "+db+"."+table+" (event_id, platform, kind, id, observed_at, version, text)")
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range rows {
		if err := b.Append(fmt.Sprintf("t%d", i), r.platform, strings.Split(r.id, ":")[1], r.id, r.at, r.version, r.text); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Send(); err != nil {
		t.Fatal(err)
	}
}

func TestClickHouse(t *testing.T) {
	admin, db, ro := testCH(t)
	ctx := context.Background()
	dec := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	nov := time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)
	an := func(id, kind, lang, d string, version, cv int64) analysisRow {
		return analysisRow{platform: strings.Split(id, ":")[0], id: id, kind: kind, lang: lang, dialect: d, purpose: "", at: dec,
			version: version, contentVersion: cv}
	}
	var as []analysisRow
	var comments []textRow
	rng := rand.New(rand.NewPCG(7, 8))
	for i := 0; i < 300; i++ {
		d := []string{"iraqi", "egyptian"}[i%2]
		id := fmt.Sprintf("fb:comment:%d", 1000+i)
		as = append(as, an(id, "comment", "ar", d, 1, 1))
		comments = append(comments, textRow{"fb", id, phrase(rng, d), dec.Add(-time.Hour), 1})
	}
	audit := an("fb:comment:1", "comment", "ar", "egyptian", 2, 1)
	audit.purpose = "audit"
	refused := an("fb:comment:3", "comment", "ar", "iraqi", 1, 1)
	refused.refused = true
	early := an("fb:comment:7", "comment", "ar", "iraqi", 1, 1)
	early.at = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	as = append(as,
		an("fb:comment:1", "comment", "ar", "iraqi", 1, 1), audit, // an audit never wins
		an("fb:comment:2", "comment", "ar", "gulf", 1, 1), an("fb:comment:2", "comment", "ar", "egyptian", 2, 2), // the latest wins
		refused, an("fb:comment:4", "comment", "en", "none", 1, 1), early,
		an("fb:post:5", "post", "ar", "msa", 1, 1), an("ig:comment:6", "comment", "ar", "other", 1, 1))
	insertAnalyses(t, admin, db, as)
	comments = append(comments,
		textRow{"fb", "fb:comment:1", "شلون شكو ماكو هسه", dec.Add(-time.Hour), 1},
		textRow{"fb", "fb:comment:2", "ازيك عايز كده اوي", nov, 2}, // observed the month before
		textRow{"fb", "fb:comment:2", "older version", nov, 1},
		textRow{"fb", "fb:comment:3", "شلون", dec, 1},
		textRow{"ig", "ig:comment:6", "واش راك لاباس خويا", dec, 1})
	insertTexts(t, admin, db, "comments", comments)
	insertTexts(t, admin, db, "posts", []textRow{{"fb", "fb:post:5", "إن الشركة تعلن عن افتتاح فرعها الجديد", dec, 1}})

	if _, err := archive.ConfigFromEnv(func(string) string { return "" }); err == nil {
		t.Fatal("a config without a host")
	}
	src, err := OpenCH(ctx, ro)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	w := Window{From: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), Until: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	kinds := []string{"comment", "post"}
	if err := src.Check(ctx, kinds); err != nil {
		t.Fatal(err)
	}

	// The labels: latest analysis in the window, no audit, not refused,
	// Arabic of a known dialect, of the kinds asked for.
	var got []string
	read, err := src.Labels(ctx, w, []string{"comment"}, 0, func(l Label) {
		if !strings.HasPrefix(l.ID, "fb:comment:1") || len(l.ID) < 14 {
			got = append(got, fmt.Sprintf("%s %s %s v%d %s", l.ID, l.Kind, l.Dialect, l.ContentVersion, l.Month.Format("2006-01")))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	want := []string{"fb:comment:1 comment iraqi v1 2026-12", "fb:comment:2 comment egyptian v2 2026-12", "ig:comment:6 comment other v1 2026-12"}
	if fmt.Sprint(got) != fmt.Sprint(want) || read == 0 {
		t.Fatalf("labels %q (read %d), want %q", got, read, want)
	}

	plan, err := Estimate(ctx, src, Options{Window: w, Kinds: kinds})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Labels != uint64(len(as)-1) || len(plan.Texts) != 4 || plan.Total < plan.Labels+uint64(len(comments)) {
		t.Fatalf("plan %+v", plan)
	}

	// A read over its limit fails rather than read more.
	if _, err := src.Texts(ctx, Pass{Kind: "comment", Platform: "fb", Month: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		[]string{"fb:comment:1"}, 1, func(Text) {}); err == nil || !strings.Contains(err.Error(), "code: 158") {
		t.Fatalf("a read over max_rows_to_read: %v", err) // TOO_MANY_ROWS
	}

	res, err := Train(ctx, src, Options{Window: w, Kinds: kinds, MaxN: 4, MinDF: 2, Bits: 16}, &Budget{Total: 1e6, PerHour: 1e6}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.NotFound != 0 || res.Passes != 4 || res.Labels["msa"] != 1 || res.Labels["iraqi"] != 151 || res.RowsRead == 0 {
		t.Fatalf("result %+v", res)
	}
	taken := res.Counts.Calibrate + res.Counts.Test + res.Counts.Duplicates + res.Counts.NoLetters
	for _, n := range res.Counts.Train {
		taken += n
	}
	if taken != 304 || res.Counts.NoLetters != 0 {
		t.Fatalf("counts %+v", res.Counts)
	}

	// A table without a column read is named.
	if err := admin.Exec(ctx, "ALTER TABLE "+db+".posts DROP COLUMN text"); err != nil {
		t.Fatal(err)
	}
	if err := src.Check(ctx, kinds); err == nil || !strings.Contains(err.Error(), "posts has no column text") {
		t.Fatalf("check: %v", err)
	}
}
