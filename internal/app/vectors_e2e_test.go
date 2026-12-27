package app_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// platformTexts are the platform's tables with what the vectors need of them,
// and those of the vectors.
var platformTexts = []string{
	`CREATE TABLE %[1]s.comments (event_id String, platform LowCardinality(String), id String, observed_at DateTime64(6, 'UTC'), version Int64, text String,
		text_hash FixedString(16) MATERIALIZED sipHash128(text), written_at DateTime64(3, 'UTC') DEFAULT now64(3), INDEX idx_written_at written_at TYPE minmax GRANULARITY 1)
	ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(observed_at) ORDER BY (platform, id, version, event_id)`,
	`CREATE TABLE %[1]s.posts (event_id String, platform LowCardinality(String), id String, observed_at DateTime64(6, 'UTC'), version Int64, title String, text String, description String,
		full_text String ALIAS arrayStringConcat(arrayFilter(x -> match(x, '\\S'), [title, text, description]), '\n\n'),
		text_hash FixedString(16) MATERIALIZED sipHash128(arrayStringConcat(arrayFilter(x -> match(x, '\\S'), [title, text, description]), '\n\n')),
		written_at DateTime64(3, 'UTC') DEFAULT now64(3), INDEX idx_written_at written_at TYPE minmax GRANULARITY 1)
	ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(observed_at) ORDER BY (platform, id, version, event_id)`,
	`CREATE TABLE %[1]s.media_analysis (event_id String, platform LowCardinality(String), id String, observed_at DateTime64(6, 'UTC'), version Int64,
		text_in_image String, description String, transcript String, text_in_image_hash FixedString(16) MATERIALIZED sipHash128(text_in_image),
		description_hash FixedString(16) MATERIALIZED sipHash128(description), transcript_hash FixedString(16) MATERIALIZED sipHash128(transcript),
		written_at DateTime64(3, 'UTC') DEFAULT now64(3), INDEX idx_written_at written_at TYPE minmax GRANULARITY 1)
	ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(observed_at) ORDER BY (platform, id, version, event_id)`,
	`CREATE TABLE %[1]s.text_vectors_512 (text_hash FixedString(16), piece UInt16, pieces UInt16, model LowCardinality(String), vector Array(Int8) CODEC(NONE),
		made_at DateTime64(3, 'UTC')) ENGINE = ReplacingMergeTree(made_at) PARTITION BY model ORDER BY (text_hash, piece) SETTINGS index_granularity = 256`,
	`CREATE TABLE %[1]s.text_vectors_1024 AS %[1]s.text_vectors_512`,
}

// TestVectorsEndToEnd: texts in a ClickHouse with a login as the job has it go
// to the model, and their vectors come out on analysis.text_vectors.v1, by the
// hash ClickHouse gave them.
func TestVectorsEndToEnd(t *testing.T) {
	addr := os.Getenv("SB_TEST_CH_ADDR")
	if addr == "" {
		t.Skip("SB_TEST_CH_ADDR not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	user, pass := os.Getenv("SB_TEST_CH_USER"), os.Getenv("SB_TEST_CH_PASSWORD")
	if user == "" {
		user, pass = "analysis", "analysis"
	}
	ch, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Username: user, Password: pass}})
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("vectors_test_%d", time.Now().UnixNano()%1e9)
	admin := func(q string, args ...any) {
		t.Helper()
		if err := ch.Exec(ctx, strings.ReplaceAll(q, "%[1]s", name), args...); err != nil {
			t.Fatalf("%.80s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{"DROP DATABASE IF EXISTS ", "DROP USER IF EXISTS ", "DROP SETTINGS PROFILE IF EXISTS ", "DROP QUOTA IF EXISTS "} {
			_ = ch.Exec(context.Background(), q+name)
		}
		_ = ch.Close()
	})
	admin("CREATE DATABASE %[1]s")
	for _, q := range platformTexts {
		admin(q)
	}
	admin("CREATE USER %[1]s IDENTIFIED WITH sha256_password BY 'job-pass'")
	for _, table := range []string{"comments", "posts", "media_analysis", "text_vectors_512", "text_vectors_1024"} {
		admin("GRANT SELECT ON %[1]s." + table + " TO %[1]s")
	}
	admin("CREATE SETTINGS PROFILE %[1]s SETTINGS readonly = 2, max_threads = 2 MIN 1 MAX 2, max_memory_usage = 2000000000 MIN 1 MAX 2000000000, max_execution_time = 120 MIN 1 MAX 120 TO %[1]s")
	admin("CREATE QUOTA %[1]s FOR INTERVAL 1 hour MAX read_rows = 2000000000 TO %[1]s")
	host, port, _ := strings.Cut(addr, ":")
	for k, v := range map[string]string{"HOST": host, "PORT": port, "SECURE": "false", "DATABASE": name, "USER": name, "PASSWORD": "job-pass"} {
		t.Setenv("CLICKHOUSE_"+k, v)
	}

	now := time.Now().UTC().Truncate(time.Second)
	admin("INSERT INTO %[1]s.comments (event_id, platform, id, observed_at, version, text) SELECT toString(number), 'tt', concat('tt:comment:', toString(number)), ?, 1, concat('comment ', toString(number % 200)) FROM numbers(1000)", now)
	admin("INSERT INTO %[1]s.comments (event_id, platform, id, observed_at, version, text) VALUES ('a', 'fb', 'fb:comment:1', ?, 1, 'has one'), ('b', 'fb', 'fb:comment:2', ?, 1, '@somebody')", now, now)
	admin("INSERT INTO %[1]s.posts (event_id, platform, id, observed_at, version, title, text) VALUES ('a', 'yt', 'yt:post:1', ?, 1, 'A title', 'and a text')", now.AddDate(0, -2, 0))
	admin("INSERT INTO %[1]s.media_analysis (event_id, platform, id, observed_at, version, text_in_image, description, transcript) VALUES ('a', 'ig', 'ig:media:1', ?, 1, 'on a sign', 'a sign', '')", now)
	admin("INSERT INTO %[1]s.text_vectors_512 (text_hash, piece, pieces, model, vector, made_at) VALUES (sipHash128('has one'), 1, 1, 'qwen3-embedding-8b', [1], now64(3))")

	var mu sync.Mutex
	asked := map[string]int{}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model, Encoding_format string //nolint:revive // the API's name
			Input                  []string
			Dimensions             int
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Model != "Qwen/Qwen3-Embedding-8B" || in.Encoding_format != "base64" || r.Header.Get("Authorization") != "Bearer a-key" {
			t.Errorf("asked for %+v, %v", in, err)
		}
		type vec struct {
			Index     int    `json:"index"`
			Embedding string `json:"embedding"`
		}
		var out struct {
			Data  []vec          `json:"data"`
			Usage map[string]int `json:"usage"`
		}
		mu.Lock()
		defer mu.Unlock()
		for i, text := range in.Input {
			asked[text]++
			b := make([]byte, 4*in.Dimensions)
			binary.LittleEndian.PutUint32(b[4*(len(text)%in.Dimensions):], math.Float32bits(-1))
			out.Data = append(out.Data, vec{i, base64.StdEncoding.EncodeToString(b)})
		}
		out.Usage = map[string]int{"prompt_tokens": 5 * len(in.Input), "total_tokens": 5 * len(in.Input)}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer model.Close()

	e := newE2E(t, ctx, []string{"contract"})
	a := e.cfg.Analysis
	a.Vectors.Enabled = true
	a.Providers["deepinfra"] = config.Provider{Kind: "openai_compat", BaseURL: model.URL, APIKey: "a-key"}
	a.Pricing["Qwen/Qwen3-Embedding-8B"] = config.ModelPrice{Input: 0.01}
	e.cfg.Analysis = a
	stop := e.run(t, ctx, "vectors")
	defer stop()

	got := map[string]*analysisv1.TextVector{}
	in, err := kgo.NewClient(kgo.SeedBrokers(e.brokers...), kgo.ConsumeTopics(e.prod.Topic(topics.AnalysisTextVectors)), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	for len(got) < 203 && ctx.Err() == nil {
		in.PollFetches(ctx).EachRecord(func(r *kgo.Record) {
			m := &analysisv1.TextVector{}
			if err := proto.Unmarshal(r.Value, m); err != nil {
				t.Error(err)
			}
			if err := conformance.TextVector(m, conformance.Options{Production: true}); err != nil {
				t.Error(err)
			}
			if want := contracts.TextVectorKey(m.TextHash, m.Piece, m.Dims, m.Model); string(r.Key) != want || got[want] != nil {
				t.Errorf("key %s, want %s; sent before: %v", r.Key, want, got[want] != nil)
			}
			head := map[string]string{}
			for _, h := range r.Headers {
				head[h.Key] = string(h.Value)
			}
			if head["sb-type"] != "securebrand.analysis.v1.TextVector" || head["sb-contract"] != contracts.Version {
				t.Errorf("headers %v", head)
			}
			got[string(r.Key)] = m
		})
	}
	if len(got) != 203 {
		t.Fatalf("%d vectors", len(got))
	}
	for text, dims := range map[string]uint32{"comment 7": 512, "A title\n\nand a text": 1024, "on a sign": 1024, "a sign": 1024} {
		var h string
		if err := ch.QueryRow(ctx, "SELECT toString(sipHash128(?))", text).Scan(&h); err != nil {
			t.Fatal(err)
		}
		m := got[contracts.TextVectorKey([]byte(h), 1, dims, "qwen3-embedding-8b")]
		if m == nil || int8(m.Vector[len(text)%int(dims)]) != -127 || asked[text] != 1 {
			t.Errorf("%q: %v, asked for %d times", text, m, asked[text])
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if asked["has one"]+asked["@somebody"] != 0 {
		t.Error("asked for a text that has a vector, or for a name")
	}
	waitFor(t, ctx, func() bool {
		return count(t, e.app, "SELECT count(*) FROM analysis.vector_sources WHERE old_done_at IS NOT NULL") == 5
	})
	if n := count(t, e.app, "SELECT (sum(tokens) / 5)::int FROM analysis.vector_days"); n != 203 {
		t.Errorf("%d texts paid for", n)
	}
}
