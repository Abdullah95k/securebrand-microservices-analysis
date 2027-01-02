package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestLoadLayers(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.yaml")
	b := filepath.Join(dir, "b.yaml")
	_ = os.WriteFile(a, []byte("kafka:\n  client_id: a\nanalysis:\n  consumer_group: g-a\n"), 0o644)
	_ = os.WriteFile(b, []byte("analysis:\n  consumer_group: g-b\n"), 0o644)
	t.Setenv("SB_ANALYSIS_KAFKA__BROKERS", "k1:9092,k2:9092")
	t.Setenv("SB_ANALYSIS_ANALYSIS__POSTGRES__MAX_CONNS", "7")
	c, err := Load(a + "," + b)
	if err != nil {
		t.Fatal(err)
	}
	if c.Kafka.ClientID != "a" || c.Analysis.ConsumerGroup != "g-b" {
		t.Fatalf("layering wrong: client %q, group %q", c.Kafka.ClientID, c.Analysis.ConsumerGroup)
	}
	if len(c.Kafka.Brokers) != 2 || c.Analysis.Postgres.MaxConns != 7 {
		t.Fatalf("env override wrong: %v %d", c.Kafka.Brokers, c.Analysis.Postgres.MaxConns)
	}
	// Defaults survive.
	if c.Service.Name != "sb-analysis" || c.HTTP.OpsAddr != ":9090" || len(c.Analysis.Routes) == 0 {
		t.Fatalf("defaults lost: %+v %+v", c.Service, c.HTTP)
	}
}

// fbs's variables no longer configure sb-analysis.
func TestOldPrefixIgnored(t *testing.T) {
	t.Setenv("FBS_KAFKA__CLIENT_ID", "fbs-name")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Kafka.ClientID != "sb-analysis" {
		t.Fatalf("client id %q", c.Kafka.ClientID)
	}
}

func TestValidateSASL(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"", "plain", "scram-sha-256", "scram-sha-512"} {
		c.Kafka.SASL.Mechanism = m
		if err := c.Validate(); err != nil {
			t.Errorf("%q refused: %v", m, err)
		}
	}
	c.Kafka.SASL.Mechanism = "gssapi"
	if c.Validate() == nil {
		t.Error("unknown mechanism accepted")
	}
}

// comments.sample_share: above 0, at most 1; 1 (all) by default; a quoted
// value from a values file reads as a number.
func TestCommentSampleShare(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Analysis.Comments.SampleShare != 1 {
		t.Errorf("default sample_share %v, want 1 (every comment)", c.Analysis.Comments.SampleShare)
	}
	for _, bad := range []float64{0, -0.1, 1.5} {
		c.Analysis.Comments.SampleShare = bad
		if c.Validate() == nil {
			t.Errorf("sample_share %v accepted", bad)
		}
	}
	f := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(f, []byte("analysis:\n  comments:\n    sample_share: \"0.10\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := Load(f); err != nil || c.Analysis.Comments.SampleShare != 0.10 {
		t.Fatalf("quoted 0.10: %v %v", c, err)
	}
}

// media.recent_first is off by default; its deadline share is a share,
// and needs its window while recent_first is on.
func TestMediaRecentFirst(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	m := c.Analysis.Media
	if m.RecentFirst != 0 || m.DeadlineShare != 0.25 || m.DeadlineWithin != 12*time.Hour {
		t.Errorf("defaults recent_first %v, deadline_share %v, deadline_within %v; want off, 0.25, 12h", m.RecentFirst, m.DeadlineShare, m.DeadlineWithin)
	}
	if c.Analysis.Media.PagesFirst {
		t.Error("analysis.media.pages_first is on by default")
	}
	for _, bad := range []func(*AnalysisMedia){
		func(m *AnalysisMedia) { m.DeadlineShare = 1.5 },
		func(m *AnalysisMedia) { m.DeadlineShare = -0.1 },
		func(m *AnalysisMedia) { m.RecentFirst = -time.Hour },
		func(m *AnalysisMedia) { m.RecentFirst, m.DeadlineWithin = 6*time.Hour, 0 },
	} {
		c.Analysis.Media = m
		bad(&c.Analysis.Media)
		if c.Validate() == nil {
			t.Errorf("media %+v accepted", c.Analysis.Media)
		}
	}
	c.Analysis.Media = m
	c.Analysis.Media.RecentFirst = 6 * time.Hour
	if err := c.Validate(); err != nil {
		t.Errorf("recent_first 6h refused: %v", err)
	}
}

// TestPastReadingsConfig: past readings are off by default; they are taken
// only while they are counted too, and a sweep needs its pace.
func TestPastReadingsConfig(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Analysis.Past != (AnalysisPast{SweepEvery: 30 * time.Minute}) {
		t.Errorf("defaults %+v", c.Analysis.Past)
	}
	for p, ok := range map[AnalysisPast]bool{{Enabled: true, SweepEvery: time.Minute}: true, {Enabled: true, Apply: true, SweepEvery: time.Minute}: true,
		{Apply: true, SweepEvery: time.Minute}: false, {Enabled: true}: false} {
		c.Analysis.Past = p
		if err := c.Validate(); (err == nil) != ok {
			t.Errorf("%+v: %v", p, err)
		}
	}
}

// TestMediaBatchConfig: batches of old pictures are off by default with
// values that hold once they are on, and a batch must be filled and sent
// before its requests would be closed as not sent.
func TestMediaBatchConfig(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	b := c.Analysis.Media.Batch
	if b != (MediaBatch{MaxRequests: 500, MaxBytes: 64 << 20, MaxWait: 5 * time.Minute, MaxOpen: 30}) {
		t.Fatalf("defaults %+v", b)
	}
	for name, edit := range map[string]func(*MediaBatch){
		"":                func(*MediaBatch) {},
		"no pictures":     func(b *MediaBatch) { b.MaxRequests = 0 },
		"too many":        func(b *MediaBatch) { b.MaxRequests = 10001 },
		"too few bytes":   func(b *MediaBatch) { b.MaxBytes = 1000 },
		"too many bytes":  func(b *MediaBatch) { b.MaxBytes = 256 << 20 },
		"never sent":      func(b *MediaBatch) { b.MaxWait = 0 },
		"sent too late":   func(b *MediaBatch) { b.MaxWait = 7 * time.Minute },
		"no batch at all": func(b *MediaBatch) { b.MaxOpen = 0 },
	} {
		m := b
		m.Enabled = true
		edit(&m)
		c.Analysis.Media.Batch = m
		if err := c.Validate(); (err == nil) != (name == "") {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// analysis.media.compare (D-108): off by default; on, it asks a server of
// our own only, never a paid service, about 1,000 images at most.
func TestMediaCompare(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if d := c.Analysis.Media.Compare; d.Enabled || d.MaxImages != 1000 || d.Timeout != 10*time.Minute {
		t.Fatalf("defaults %+v", d)
	}
	own := Provider{Kind: "openai_compat", BaseURL: "http://model:8000/v1", Timeout: 10 * time.Minute}
	for name, edit := range map[string]func(*CompareConfig, *Provider){
		"":              func(*CompareConfig, *Provider) {},
		"a key":         func(_ *CompareConfig, p *Provider) { p.APIKey = "x" },
		"https":         func(_ *CompareConfig, p *Provider) { p.BaseURL = "https://api.example.com/v1" },
		"another kind":  func(_ *CompareConfig, p *Provider) { p.Kind = "anthropic" },
		"short timeout": func(_ *CompareConfig, p *Provider) { p.Timeout = time.Minute },
		"no provider":   func(m *CompareConfig, _ *Provider) { m.Provider = "nobody" },
		"no model":      func(m *CompareConfig, _ *Provider) { m.Model = "" },
		"too many":      func(m *CompareConfig, _ *Provider) { m.MaxImages = 1001 },
		"no share":      func(m *CompareConfig, _ *Provider) { m.Share = 0 },
		"too long":      func(m *CompareConfig, p *Provider) { m.Timeout, p.Timeout = time.Hour, time.Hour },
	} {
		m, p := c.Analysis.Media.Compare, own
		m.Enabled, m.Provider, m.Model = true, "own", "own-model"
		edit(&m, &p)
		cc := *c
		cc.Analysis.Media.Compare = m
		cc.Analysis.Providers = map[string]Provider{"own": p}
		for k, v := range c.Analysis.Providers {
			cc.Analysis.Providers[k] = v
		}
		if err := cc.Validate(); (err == nil) != (name == "") {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// analysis.media.facebook_results: both off by default; the
// stored ones go out only with the new ones.
func TestFacebookResults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if f := c.Analysis.Media.FacebookResults; f != (FacebookResultsConfig{StoredBatch: 500}) {
		t.Fatalf("defaults %+v", f)
	}
	for f, ok := range map[FacebookResultsConfig]bool{
		{Publish: true, StoredBatch: 500}:                       true,
		{Publish: true, PublishStored: true, StoredBatch: 500}:  true,
		{PublishStored: true, StoredBatch: 500}:                 false,
		{Publish: true, PublishStored: true}:                    false,
		{Publish: true, PublishStored: true, StoredBatch: 5001}: false,
	} {
		cc := *c
		cc.Analysis.Media.FacebookResults = f
		if err := cc.Validate(); (err == nil) != ok {
			t.Errorf("%+v: %v", f, err)
		}
	}
}

// analysis.media.video.compare: off by default, 30 videos or 72 hours; on,
// it asks another speech model than today's, on a server of our own.
func TestSpeechCompare(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	d := c.Analysis.Media.Video.Compare
	if d.Enabled || d.Videos != 30 || d.PerAccount != 2 || d.StopAfter != 72*time.Hour || d.Timeout != 20*time.Minute || d.SplitSeconds != 0 {
		t.Fatalf("defaults %+v", d)
	}
	own := Provider{Kind: "openai_compat", BaseURL: "http://model:8000/v1", TranscribeModel: "own/speech", Timeout: 20 * time.Minute}
	for name, edit := range map[string]func(*VideoConfig, *Provider){
		"":                func(*VideoConfig, *Provider) {},
		"a key":           func(_ *VideoConfig, p *Provider) { p.APIKey = "x" },
		"https":           func(_ *VideoConfig, p *Provider) { p.BaseURL = "https://api.example.com/v1" },
		"another kind":    func(_ *VideoConfig, p *Provider) { p.Kind = "openai" },
		"no model":        func(_ *VideoConfig, p *Provider) { p.TranscribeModel = "" },
		"short timeout":   func(_ *VideoConfig, p *Provider) { p.Timeout = time.Minute },
		"no provider":     func(v *VideoConfig, _ *Provider) { v.Compare.Provider = "nobody" },
		"with itself":     func(v *VideoConfig, _ *Provider) { v.STTProvider = "own" },
		"with nothing":    func(v *VideoConfig, _ *Provider) { v.STTProvider = "" },
		"no videos":       func(v *VideoConfig, _ *Provider) { v.Compare.Videos = 0 },
		"too many":        func(v *VideoConfig, _ *Provider) { v.Compare.Videos = 101 },
		"no account":      func(v *VideoConfig, _ *Provider) { v.Compare.PerAccount = 0 },
		"no end":          func(v *VideoConfig, _ *Provider) { v.Compare.StopAfter = 0 },
		"too long pieces": func(v *VideoConfig, _ *Provider) { v.Compare.SplitSeconds = 36 },
		"too long a call": func(v *VideoConfig, p *Provider) { v.Compare.Timeout, p.Timeout = time.Hour, time.Hour },
	} {
		v, p := c.Analysis.Media.Video, own
		v.STTProvider = "whisper"
		v.Compare.Enabled, v.Compare.Provider, v.Compare.SplitSeconds = true, "own", 34
		edit(&v, &p)
		cc := *c
		cc.Analysis.Media.Video = v
		cc.Analysis.Providers = map[string]Provider{}
		for k, x := range c.Analysis.Providers {
			cc.Analysis.Providers[k] = x
		}
		cc.Analysis.Providers["own"] = p
		if err := cc.Validate(); (err == nil) != (name == "") {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// analysis.media.video.stt_split_seconds: off by default (Whisper cuts for
// itself); a cut needs its 10 seconds, and no model here takes over 35.
func TestSTTSplitSeconds(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if n := c.Analysis.Media.Video.STTSplitSeconds; n != 0 {
		t.Errorf("default %d, want 0", n)
	}
	for n, ok := range map[int]bool{-1: false, 0: true, 19: false, 20: true, 34: true, 35: true, 36: false} {
		cc := *c
		cc.Analysis.Media.Video.STTSplitSeconds = n
		if err := cc.Validate(); (err == nil) != ok {
			t.Errorf("%d: %v", n, err)
		}
	}
}

// analysis.media.video.stt_max_repeats: on by default (the master, 22 Dec);
// under three, ordinary speech would be cut.
func TestSTTMaxRepeats(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if n := c.Analysis.Media.Video.STTMaxRepeats; n != 4 {
		t.Errorf("default %d, want 4", n)
	}
	for n, ok := range map[int]bool{-1: false, 0: true, 2: false, 3: true, 100: true, 101: false} {
		cc := *c
		cc.Analysis.Media.Video.STTMaxRepeats = n
		if err := cc.Validate(); (err == nil) != ok {
			t.Errorf("%d: %v", n, err)
		}
	}
}

// batch.top_up_items as a quoted string, as a gitops values file may set
// it: "0" turns the top-up off.
func TestTopUpItemsQuoted(t *testing.T) {
	for _, c := range []struct {
		yaml string
		want int
	}{{`"0"`, 0}, {`"10000"`, 10000}, {`0`, 0}} {
		f := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(f, []byte("analysis:\n  batch:\n    top_up_items: "+c.yaml+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(f)
		if err != nil {
			t.Fatalf("top_up_items %s: %v", c.yaml, err)
		}
		if cfg.Analysis.Batch.TopUpItems != c.want {
			t.Errorf("top_up_items %s read as %d, want %d", c.yaml, cfg.Analysis.Batch.TopUpItems, c.want)
		}
	}
}

// analysis.inputs: fb, fb-media and content; fb and fb-media not together.
func TestAnalysisInputs(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	for _, ok := range [][]string{{"content", "fb"}, {"content", "fb-media"}, {"fb"}, {"content"}} {
		c.Analysis.Inputs = ok
		if err := c.Validate(); err != nil {
			t.Errorf("inputs %v refused: %v", ok, err)
		}
	}
	for _, bad := range [][]string{{"fb", "fb-media"}, {"content", "x"}} {
		c.Analysis.Inputs = bad
		if c.Validate() == nil {
			t.Errorf("inputs %v accepted", bad)
		}
	}
}

func TestAnalysisPrivacyDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Analysis.Erasure.Mode != ErasureRecord || !c.Analysis.Privacy.MaskTaggedUsers || !c.Analysis.Privacy.MaskPII {
		t.Fatalf("defaults: erasure %q, mask tagged %v, mask pii %v", c.Analysis.Erasure.Mode, c.Analysis.Privacy.MaskTaggedUsers,
			c.Analysis.Privacy.MaskPII)
	}
	for _, mode := range []string{ErasureApply, ErasureOff} {
		c.Analysis.Erasure.Mode = mode
		if err := c.Validate(); err != nil {
			t.Errorf("%s refused: %v", mode, err)
		}
	}
	for _, mode := range []string{"", "delete"} {
		c.Analysis.Erasure.Mode = mode
		if c.Validate() == nil {
			t.Errorf("erasure mode %q accepted", mode)
		}
	}
}

// The platform's secret gives the database as parts; any password must
// survive, and the parts win over a default DSN.
func TestPostgresConnString(t *testing.T) {
	for _, pw := range []string{"plain", `it's a "pass" with spaces`, `back\slash'`} {
		p := Postgres{DSN: "postgres://default@localhost/x", Host: "db.internal", Port: "5433",
			Database: "analysis", User: "analysis", Password: pw, SSLMode: "require"}
		pc, err := pgxpool.ParseConfig(p.ConnString())
		if err != nil {
			t.Fatalf("%q: %v", pw, err)
		}
		cc := pc.ConnConfig
		if cc.Host != "db.internal" || cc.Port != 5433 || cc.Database != "analysis" || cc.User != "analysis" || cc.Password != pw {
			t.Fatalf("%q: parsed %s:%d/%s user %s password %q", pw, cc.Host, cc.Port, cc.Database, cc.User, cc.Password)
		}
	}
	withCA := Postgres{Host: "db", SSLMode: "require", SSLRootCert: "/etc/sb-analysis-certs/postgres-ca.pem"}.ConnString()
	if !strings.Contains(withCA, "sslrootcert='/etc/sb-analysis-certs/postgres-ca.pem'") {
		t.Fatalf("CA file missing: %q", withCA)
	}
	if got := (Postgres{DSN: "postgres://a@b/c"}).ConnString(); got != "postgres://a@b/c" {
		t.Fatalf("without host: %q", got)
	}
}

// The variables a chart maps from platform-credentials, in the platform's
// spellings.
func TestPlatformCredentialsEnv(t *testing.T) {
	for k, v := range map[string]string{
		"SB_ANALYSIS_POSTGRES__HOST":         "pg.platform",
		"SB_ANALYSIS_POSTGRES__PORT":         "5432",
		"SB_ANALYSIS_POSTGRES__DATABASE":     "analysis",
		"SB_ANALYSIS_POSTGRES__USER":         "analysis",
		"SB_ANALYSIS_POSTGRES__PASSWORD":     "p@ss:w/rd",
		"SB_ANALYSIS_POSTGRES__SSLMODE":      "verify-full",
		"SB_ANALYSIS_KAFKA__BROKERS":         "k1:9093,k2:9093",
		"SB_ANALYSIS_KAFKA__SASL__MECHANISM": "SCRAM-SHA-512",
		"SB_ANALYSIS_KAFKA__SASL__USERNAME":  "analysis-kafka",
		"SB_ANALYSIS_KAFKA__TLS__ENABLED":    "true",
		"SB_ANALYSIS_S3__ENDPOINT":           "https://s3.platform:443/",
		"SB_ANALYSIS_VALKEY__HOST":           "valkey.platform",
		"SB_ANALYSIS_VALKEY__PORT":           "25061",
		"SB_ANALYSIS_VALKEY__TLS__ENABLED":   "true",
	} {
		t.Setenv(k, v)
	}
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	pc, err := pgxpool.ParseConfig(c.Postgres.ConnString())
	if err != nil || pc.ConnConfig.Host != "pg.platform" || pc.ConnConfig.Password != "p@ss:w/rd" {
		t.Fatalf("postgres: %v %+v", err, pc)
	}
	if len(c.Kafka.Brokers) != 2 || c.Kafka.SASL.Mechanism != "scram-sha-512" || c.Kafka.SASL.Username != "analysis-kafka" || !c.Kafka.TLS.Enabled {
		t.Fatalf("kafka: %+v", c.Kafka)
	}
	if c.S3.Endpoint != "s3.platform:443" || !c.S3.UseSSL {
		t.Fatalf("s3: %+v", c.S3)
	}
	if c.Valkey.Address() != "valkey.platform:25061" || !c.Valkey.TLS.Enabled {
		t.Fatalf("valkey: %+v", c.Valkey)
	}
	if got := (Valkey{Addr: "localhost:6379"}).Address(); got != "localhost:6379" {
		t.Fatalf("valkey addr: %q", got)
	}
	if got := (Valkey{Host: "v"}).Address(); got != "v:6379" {
		t.Fatalf("valkey default port: %q", got)
	}
}

// No unlimited budget by accident: a daily cap of 0 (none) is refused
// outside dev unless allow_unlimited says so on purpose.
func TestBudgetNeverUnlimitedByAccident(t *testing.T) {
	for name, tc := range map[string]struct {
		env       string
		daily     float64
		allow, ok bool
	}{
		"prod, no cap":                 {"prod", 0, false, false},
		"prod, no cap on purpose":      {"prod", 0, true, true},
		"prod, $5":                     {"prod", 5, false, true},
		"pilot, no cap":                {"pilot", 0, false, false},
		"pilot, $5":                    {"pilot", 5, false, true},
		"staging, no cap":              {"staging", 0, false, false},
		"no env set, no cap":           {"", 0, false, false},
		"dev, no cap (local and test)": {"dev", 0, false, true},
	} {
		c, err := Load("")
		if err != nil {
			t.Fatal(err)
		}
		c.Service.Env, c.Analysis.Budget.DailyUSD, c.Analysis.Budget.AllowUnlimited = tc.env, tc.daily, tc.allow
		if err := c.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The chart's production values set the cap; Load must accept them as a
// production file would arrive (env prod, $5).
func TestProductionBudgetFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "prod.yaml")
	_ = os.WriteFile(f, []byte("service: {env: prod}\nanalysis:\n  budget: {daily_usd: 5}\n"), 0o644)
	c, err := Load(f)
	if err != nil {
		t.Fatal(err)
	}
	if c.Analysis.Budget.DailyUSD != 5 || c.Analysis.Budget.AllowUnlimited {
		t.Fatalf("budget %+v", c.Analysis.Budget)
	}
	_ = os.WriteFile(f, []byte("service: {env: prod}\n"), 0o644)
	if _, err := Load(f); err == nil || !strings.Contains(err.Error(), "allow_unlimited") {
		t.Fatalf("a production file without a cap loaded: %v", err)
	}
}

// TestKeywordsDefaults: the keyword variants are off until a list file is
// set; then they run on Haiku with their own budget line of $1 a day, and
// a missing provider, model or size is refused.
func TestKeywordsDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	k := c.Analysis.Keywords
	if k.File != "" || k.Route.Provider != "anthropic" || k.Route.Model != "claude-haiku-5-5" || k.Route.DailyUSD != 1 ||
		k.Route.Thinking != "off" || k.PerRequest != 10 || k.MaxVariants != 30 || k.Every != 10*time.Minute {
		t.Errorf("defaults %+v", k)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("defaults refused: %v", err)
	}
	k.File = "/etc/sb-analysis-keywords/keywords.tsv"
	for _, bad := range []func(*AnalysisKeywords){
		func(k *AnalysisKeywords) { k.Route.Provider = "nope" },
		func(k *AnalysisKeywords) { k.Route.Model = "" },
		func(k *AnalysisKeywords) { k.Route.MaxTokens = 0 },
		func(k *AnalysisKeywords) { k.PerRequest = 0 },
		func(k *AnalysisKeywords) { k.MaxVariants = 0 },
		func(k *AnalysisKeywords) { k.Every = 0 },
	} {
		c.Analysis.Keywords = k
		bad(&c.Analysis.Keywords)
		if c.Validate() == nil {
			t.Errorf("keywords %+v accepted", c.Analysis.Keywords)
		}
	}
	c.Analysis.Keywords = k
	if err := c.Validate(); err != nil {
		t.Errorf("a list file refused: %v", err)
	}
}

// analysis.embed (D-094): the own server needs its url; an outside
// provider needs no url but must name an openai_compat provider; its
// budget line is a dollar amount, 3 by default, and a quoted value from a
// values file reads as a number.
func TestEmbedProvider(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Analysis.Embed.Provider != "" || c.Analysis.Embed.DailyUSD != 3 {
		t.Fatalf("defaults: provider %q, daily_usd %v", c.Analysis.Embed.Provider, c.Analysis.Embed.DailyUSD)
	}
	c.Analysis.Embed.Enabled = true
	if c.Validate() == nil {
		t.Error("the own server without a url accepted")
	}
	c.Analysis.Embed.Provider, c.Analysis.Embed.Model = "openai", "text-embedding-3-large"
	if err := c.Validate(); err != nil {
		t.Errorf("openai without a url refused: %v", err)
	}
	for _, p := range []string{"anthropic", "nobody"} {
		c.Analysis.Embed.Provider = p
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "openai_compat") {
			t.Errorf("provider %q: %v", p, err)
		}
	}
	c.Analysis.Embed.Provider, c.Analysis.Embed.DailyUSD = "openai", -1
	if c.Validate() == nil {
		t.Error("a negative daily_usd accepted")
	}
	t.Setenv("SB_ANALYSIS_ANALYSIS__EMBED__DAILY_USD", "2.5")
	t.Setenv("SB_ANALYSIS_ANALYSIS__EMBED__PROVIDER", "openai")
	c, err = Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Analysis.Embed.DailyUSD != 2.5 || c.Analysis.Embed.Provider != "openai" {
		t.Errorf("from the environment: provider %q, daily_usd %v", c.Analysis.Embed.Provider, c.Analysis.Embed.DailyUSD)
	}
}

// analysis.vectors (D-153, D-156): off by default, and switching it on is
// enough; a model without a price would have no limit.
func TestVectors(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if v := c.Analysis.Vectors; v.Enabled || v.Dims != 1024 || v.CommentDims != 512 || v.DailyUSD != 3 || !v.Older {
		t.Fatalf("defaults: %+v", v)
	}
	c.Analysis.Vectors.Enabled = true
	if err := c.Validate(); err != nil {
		t.Errorf("switched on: %v", err)
	}
	for name, change := range map[string]func(*AnalysisVectors){
		"daily_usd": func(v *AnalysisVectors) { v.DailyUSD = 0 }, "price": func(v *AnalysisVectors) { v.Model = "another" },
		"openai_compat": func(v *AnalysisVectors) { v.Provider = "anthropic" }, "posts, media or comments": func(v *AnalysisVectors) { v.Posts, v.Media, v.Comments = false, false, false },
	} {
		old := c.Analysis.Vectors
		change(&c.Analysis.Vectors)
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
		c.Analysis.Vectors = old
	}
}

// analysis.keywords.discover (REQ-027): off by default with the agreed
// thresholds; on, it needs the owner's list and sane numbers.
func TestDiscoverDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	d := c.Analysis.Keywords.Discover
	if d.Enabled || d.MinItems != 5 || d.MinAuthors != 1 || d.MinSources != 1 || d.MinLift != 3 || d.RisingFactor != 3 ||
		d.RisingMinItems != 10 || d.MaxWords != 3 || d.Settle != 3*time.Hour || d.BackfillDays != 7 || d.MinEntityItems != 5 ||
		d.PerRequest != 25 || d.MinRelevance != 0.7 || d.MaxPerGroup != 0 || d.MaxActive != 0 || d.ExpireAfter != 45*24*time.Hour || !d.Publish ||
		d.AskAgainAfter != 30*24*time.Hour || d.RecheckAfter != 30*24*time.Hour || d.EvidenceFactor != 3 || d.Snippets != 3 {
		t.Fatalf("defaults %+v", d)
	}
	c.Analysis.Keywords.Discover.Enabled = true
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "discover needs keywords.file") {
		t.Fatalf("on without the list: %v", err)
	}
	c.Analysis.Keywords.File = "/etc/sb-analysis-keywords/keywords.tsv"
	if err := c.Validate(); err != nil {
		t.Fatalf("on with the list: %v", err)
	}
	c.Analysis.Keywords.Discover.RisingFactor = 1
	if c.Validate() == nil {
		t.Error("rising_factor 1 accepted")
	}
	c.Analysis.Keywords.Discover.RisingFactor = 3
	c.Analysis.Keywords.Discover.MinRelevance = 1.5
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "min_relevance") {
		t.Errorf("min_relevance 1.5: %v", err)
	}
}

// analysis.keywords.discover.everyday: off by default; to apply it has to
// compare, and to compare the discovery has to run.
func TestEverydayDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	d := &c.Analysis.Keywords.Discover
	if d.Everyday != (AnalysisEveryday{Days: 28, Times: 3, MinPosts: 5, MinAccounts: 2}) {
		t.Fatalf("defaults %+v", d.Everyday)
	}
	c.Analysis.Keywords.File = "/etc/sb-analysis-keywords/keywords.tsv"
	on := d.Everyday
	on.Enabled, on.Apply = true, true
	d.Everyday = on
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "discover.everyday needs") {
		t.Fatalf("on without the discovery: %v", err)
	}
	d.Enabled = true
	if err := c.Validate(); err != nil {
		t.Fatalf("on with the discovery: %v", err)
	}
	for name, change := range map[string]func(*AnalysisEveryday){
		"apply without enabled": func(e *AnalysisEveryday) { e.Enabled = false },
		"days 6":                func(e *AnalysisEveryday) { e.Days = 6 },
		"days 61":               func(e *AnalysisEveryday) { e.Days = 61 },
		"times 1":               func(e *AnalysisEveryday) { e.Times = 1 },
		"min_posts 0":           func(e *AnalysisEveryday) { e.MinPosts = 0 },
		"min_accounts 0":        func(e *AnalysisEveryday) { e.MinAccounts = 0 },
	} {
		d.Everyday = on
		change(&d.Everyday)
		if c.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// analysis.faces (REQ-028 F1): off by default with the design note's
// settings; on, it needs the server's url and sane numbers. The portal's
// face actions (F5) are off, and need their consumer group when on.
func TestFacesDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	f := c.Analysis.Faces
	if f.Enabled || f.URL != "" || f.MinFacePx != 40 || f.MinScore != 0.8 || f.MaxYaw != 0.45 || f.MinSharpness != 0 ||
		f.MaxFaces != 30 || f.DetectMaxSide != 1280 || f.CropQuality != 90 || f.Timeout != 30*time.Second ||
		f.AvatarDailyCap != 200000 || f.AvatarFirst != (AvatarFirst{Comments: 3, Pages: 2}) ||
		f.Actions != (AnalysisFaceActions{ConsumerGroup: "analysis-face-actions"}) {
		t.Fatalf("defaults: %+v", f)
	}
	c.Analysis.Faces.Enabled = true
	if c.Validate() == nil {
		t.Error("faces on without a url accepted")
	}
	c.Analysis.Faces.URL = "http://sba-faces:80"
	if err := c.Validate(); err != nil {
		t.Errorf("faces on with the defaults and a url refused: %v", err)
	}
	for name, bad := range map[string]func(*AnalysisFaces){
		"min_face_px":     func(f *AnalysisFaces) { f.MinFacePx = 0 },
		"min_score":       func(f *AnalysisFaces) { f.MinScore = 1.5 },
		"max_yaw":         func(f *AnalysisFaces) { f.MaxYaw = -1 },
		"min_sharpness":   func(f *AnalysisFaces) { f.MinSharpness = -1 },
		"max_faces":       func(f *AnalysisFaces) { f.MaxFaces = 0 },
		"detect_max_side": func(f *AnalysisFaces) { f.DetectMaxSide = 100 },
		"crop_quality":    func(f *AnalysisFaces) { f.CropQuality = 101 },
		"timeout":         func(f *AnalysisFaces) { f.Timeout = 0 },
		"actions":         func(f *AnalysisFaces) { f.Actions = AnalysisFaceActions{Enabled: true} },
		"avatar_first":    func(f *AnalysisFaces) { f.AvatarFirst = AvatarFirst{Enabled: true, Comments: 3} },
		"its apply alone": func(f *AnalysisFaces) { f.AvatarFirst.Apply = true },
	} {
		c2 := *c
		bad(&c2.Analysis.Faces)
		if err := c2.Validate(); err == nil || !strings.Contains(err.Error(), "analysis.faces") {
			t.Errorf("%s: %v", name, err)
		}
	}
	t.Setenv("SB_ANALYSIS_ANALYSIS__FACES__MIN_FACE_PX", "60")
	if c, err = Load(""); err != nil || c.Analysis.Faces.MinFacePx != 60 {
		t.Errorf("from the environment: %v %v", c.Analysis.Faces.MinFacePx, err)
	}
}

// analysis.erasure.hash_key is hex, 32 bytes or more; an invalid one is
// refused without the error showing it.
func TestErasureHashKey(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Analysis.Erasure.Key() != nil {
		t.Fatal("a key without one set")
	}
	c.Analysis.Erasure.HashKey = strings.Repeat("ab", 32)
	if err := c.Validate(); err != nil {
		t.Fatalf("64 hex characters refused: %v", err)
	}
	if k := c.Analysis.Erasure.Key(); len(k) != 32 || k[0] != 0xab {
		t.Fatalf("decoded %x", k)
	}
	for _, bad := range []string{strings.Repeat("ab", 16), strings.Repeat("zz", 32), strings.Repeat("k", 64)} {
		c.Analysis.Erasure.HashKey = bad
		err := c.Validate()
		if err == nil {
			t.Errorf("%d characters accepted", len(bad))
		} else if strings.Contains(err.Error(), bad) {
			t.Errorf("the error shows the key: %v", err)
		}
	}
}

// The files a collector withdrew are read by default, in a consumer group of
// their own, which is required while they are.
func TestWithdrawnMediaDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	e := &c.Analysis.Erasure
	if !e.WithdrawnMedia || e.WithdrawnGroup == "" || e.WithdrawnGroup == e.ConsumerGroup {
		t.Fatalf("defaults: %v, group %q beside %q", e.WithdrawnMedia, e.WithdrawnGroup, e.ConsumerGroup)
	}
	e.WithdrawnGroup = ""
	if c.Validate() == nil {
		t.Error("read without a consumer group")
	}
	e.WithdrawnMedia = false
	if err := c.Validate(); err != nil {
		t.Errorf("off, and still wants a group: %v", err)
	}
}

// analysis.location (owner D-101): off by default, every record when on
// (the owner, 21 Dec), in a consumer group of its own; on, it needs a
// publish setting it knows, the group, and an interval and batch.
func TestLocationDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if l := c.Analysis.Location; l != (AnalysisLocation{Publish: LocationPublishAll, ConsumerGroup: "analysis-location", Every: time.Minute, Batch: 500}) {
		t.Fatalf("defaults %+v", l)
	}
	c.Analysis.Location.Enabled = true
	if err := c.Validate(); err != nil {
		t.Fatalf("on with the defaults: %v", err)
	}
	for name, bad := range map[string]func(*AnalysisLocation){
		"publish":        func(l *AnalysisLocation) { l.Publish = "some" },
		"consumer_group": func(l *AnalysisLocation) { l.ConsumerGroup = "" },
		"every":          func(l *AnalysisLocation) { l.Every = 0 },
		"batch":          func(l *AnalysisLocation) { l.Batch = 0 },
		"reread":         func(l *AnalysisLocation) { l.Reread = -1 },
		"reread, off":    func(l *AnalysisLocation) { l.Enabled, l.Reread = false, 1 },
	} {
		cc := *c
		bad(&cc.Analysis.Location)
		if err := cc.Validate(); err == nil || !strings.Contains(err.Error(), "analysis.location") {
			t.Errorf("%s: %v", name, err)
		}
	}
	c.Analysis.Location.Publish, c.Analysis.Location.Reread = LocationPublishPublic, 1
	if err := c.Validate(); err != nil {
		t.Errorf("public: %v", err)
	}
}

// analysis.audience (owner D-101, L5a): off by default; on, it keeps at
// least 31 days of rows and needs an interval and a batch.
func TestAudienceDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	mix := AnalysisAudienceMix{WindowDays: 30, After: 30 * time.Minute, Every: 5 * time.Minute, Batch: 500}
	if a := c.Analysis.Audience; a != (AnalysisAudience{KeepDays: 35, Every: time.Hour, Batch: 50000, Mix: mix}) {
		t.Fatalf("defaults %+v", a)
	}
	c.Analysis.Audience.Mix.Enabled = true
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "analysis.audience.mix") {
		t.Fatalf("the mix without the network: %v", err)
	}
	c.Analysis.Audience.Enabled = true
	if err := c.Validate(); err != nil {
		t.Fatalf("on with the defaults: %v", err)
	}
	for name, bad := range map[string]func(*AnalysisAudience){
		"keep_days": func(a *AnalysisAudience) { a.KeepDays = 30 },
		"every":     func(a *AnalysisAudience) { a.Every = 0 },
		"batch":     func(a *AnalysisAudience) { a.Batch = 0 },
		"window":    func(a *AnalysisAudience) { a.Mix.WindowDays = a.KeepDays },
		"after":     func(a *AnalysisAudience) { a.Mix.After = 24 * time.Hour },
		"mix every": func(a *AnalysisAudience) { a.Mix.Every = 0 },
		"mix batch": func(a *AnalysisAudience) { a.Mix.Batch = 0 },
	} {
		cc := *c
		bad(&cc.Analysis.Audience)
		if err := cc.Validate(); err == nil || !strings.Contains(err.Error(), "analysis.audience") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// analysis.dialect (owner D-101, L2b): off by default, no model, 0.6 and
// 128 MiB; on, it needs the comment network and sane values.
func TestDialectDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if d := c.Analysis.Dialect; d != (AnalysisDialect{MinConfidence: 0.6, MaxModelMiB: 128}) {
		t.Fatalf("defaults %+v", d)
	}
	c.Analysis.Dialect.Enabled = true
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "analysis.dialect") {
		t.Fatalf("the detector without the network: %v", err)
	}
	c.Analysis.Audience.Enabled = true
	if err := c.Validate(); err != nil {
		t.Fatalf("on with the defaults: %v", err)
	}
	for name, bad := range map[string]func(*AnalysisDialect){
		"model_id":       func(d *AnalysisDialect) { d.ModelID = -1 },
		"min_confidence": func(d *AnalysisDialect) { d.MinConfidence = 1.5 },
		"negative":       func(d *AnalysisDialect) { d.MinConfidence = -0.1 },
		"max_model_mib":  func(d *AnalysisDialect) { d.MaxModelMiB = 0 },
	} {
		cc := *c
		bad(&cc.Analysis.Dialect)
		if err := cc.Validate(); err == nil || !strings.Contains(err.Error(), "analysis.dialect") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// analysis.client_sources (contracts v1.13.0, owner D-102): off, its own
// consumer group, and not applied by default; on, it needs a group.
func TestClientSourcesDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if s := c.Analysis.Clients; s != (AnalysisClients{ConsumerGroup: "analysis-client-sources"}) {
		t.Fatalf("defaults %+v", s)
	}
	c.Analysis.Clients.Enabled = true
	if err := c.Validate(); err != nil {
		t.Fatalf("on with the defaults: %v", err)
	}
	c.Analysis.Clients.ConsumerGroup = ""
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "analysis.client_sources") {
		t.Fatalf("no group: %v", err)
	}
}

// analysis.tracked_names (contracts v1.16.0, owner D-112): off, with its
// own consumer group, by default; on, it needs a group.
func TestTrackedNamesDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if n := c.Analysis.Names; n.Enabled || n.Apply || n.ConsumerGroup != "analysis-tracked-names" || n.DailyLimit != 20_000 ||
		n.HeldDays != 30 || len(n.Release) != 0 || len(n.HoldBack) != 0 {
		t.Fatalf("defaults %+v", n)
	}
	c.Analysis.Names.Apply = true
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "analysis.tracked_names.apply") {
		t.Fatalf("apply without enabled: %v", err)
	}
	c.Analysis.Names.Enabled = true
	if err := c.Validate(); err != nil {
		t.Fatalf("on with the defaults: %v", err)
	}
	for days, ok := range map[int]bool{0: true, -1: false} { // 0: no look back
		c.Analysis.Names.HeldDays = days
		if err := c.Validate(); (err == nil) != ok {
			t.Fatalf("held_days %d: %v", days, err)
		}
	}
	c.Analysis.Names.HeldDays = 30
	c.Analysis.Names.Release, c.Analysis.Names.HoldBack = []string{"01-ab/0"}, []string{"01-ab/12"}
	if err := c.Validate(); err != nil {
		t.Fatalf("a person's choices: %v", err)
	}
	for _, bad := range []string{"", "12", "/12", "01-ab/", "01-ab/-1", "01-ab/x"} {
		c.Analysis.Names.HoldBack = []string{bad}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "analysis.tracked_names.hold_back") {
			t.Errorf("%q: %v", bad, err)
		}
	}
	c.Analysis.Names.HoldBack = nil
	c.Analysis.Names.ConsumerGroup = ""
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "analysis.tracked_names") {
		t.Fatalf("no group: %v", err)
	}
}

func TestTrackedBrands(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if b := c.Analysis.Brands; b != (AnalysisBrands{ConsumerGroup: "analysis-tracked-brands"}) || c.Analysis.Keywords.Discover.Actions.Outcomes {
		t.Fatalf("not off by default: %+v, outcomes %v", b, c.Analysis.Keywords.Discover.Actions.Outcomes)
	}
	t.Setenv("SB_ANALYSIS_ANALYSIS__TRACKED_BRANDS__CONSUMER_GROUP", "")
	if _, err := Load(""); err != nil {
		t.Errorf("off, no group: %v", err)
	}
	t.Setenv("SB_ANALYSIS_ANALYSIS__TRACKED_BRANDS__ENABLED", "true")
	if _, err := Load(""); err == nil {
		t.Error("on without a consumer group accepted")
	}
}

// TestHistoryLine: the line for old text is off by default, takes its amounts
// from the environment, and is refused without the order it pays in.
func TestHistoryLine(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Analysis.History.Line.On() {
		t.Fatalf("on by default: %+v", c.Analysis.History.Line)
	}
	t.Setenv("SB_ANALYSIS_ANALYSIS__HISTORY__LINE__DAILY_USD", "5")
	t.Setenv("SB_ANALYSIS_ANALYSIS__HISTORY__LINE__TOTAL_USD", "60")
	t.Setenv("SB_ANALYSIS_ANALYSIS__HISTORY__NEWEST_FIRST", "true")
	if c, err = Load(""); err != nil {
		t.Fatal(err)
	}
	if l := c.Analysis.History.Line; l != (HistoryLine{DailyUSD: 5, TotalUSD: 60}) || !l.On() {
		t.Fatalf("line %+v", l)
	}
	if err := c.Analysis.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Analysis.History.NewestFirst = false
	if err := c.Analysis.Validate(); err == nil || !strings.Contains(err.Error(), "newest_first") {
		t.Fatalf("a line without the order: %v", err)
	}
	c.Analysis.History.Line = HistoryLine{DailyUSD: -1}
	if err := c.Analysis.Validate(); err == nil {
		t.Fatal("a negative amount was accepted")
	}
}

// TestCommentsFull: the set read in full is off by default, its line of money
// too, which needs the reading and the order it pays in.
// TestChosenComments: pictures of chosen comments only, off by default and
// then TikTok's.
func TestChosenComments(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	m := c.Analysis.Media.ChosenComments
	if m.Enabled || m.Wait != 24*time.Hour || !slices.Equal(m.Platforms, []string{"tiktok"}) {
		t.Fatalf("by default %+v", m)
	}
	t.Setenv("SB_ANALYSIS_ANALYSIS__MEDIA__CHOSEN_COMMENTS__ENABLED", "true")
	t.Setenv("SB_ANALYSIS_ANALYSIS__MEDIA__CHOSEN_COMMENTS__PLATFORMS", "tiktok,facebook")
	if c, err = Load(""); err != nil {
		t.Fatal(err)
	}
	m = c.Analysis.Media.ChosenComments
	if !m.Enabled || !slices.Equal(m.Platforms, []string{"tiktok", "facebook"}) {
		t.Fatalf("%+v", m)
	}
	for name, x := range map[string]struct {
		c  ChosenComments
		ok bool
	}{
		"no wait":         {ChosenComments{Enabled: true, Platforms: []string{"tiktok"}}, true},
		"off, none named": {ChosenComments{}, true},
		"on, none named":  {ChosenComments{Enabled: true, Wait: time.Hour}, false},
		"a negative wait": {ChosenComments{Platforms: []string{"tiktok"}, Wait: -time.Hour}, false},
	} {
		c.Analysis.Media.ChosenComments = x.c
		if err := c.Analysis.Validate(); (err == nil) != x.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCommentsFull(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if f := c.Analysis.Comments.Full; f != (CommentsFull{Days: 30}) {
		t.Fatalf("by default %+v", f)
	}
	for k, v := range map[string]string{"ENABLED": "true", "DAYS": "14", "LINE__DAILY_USD": "3", "LINE__TOTAL_USD": "20"} {
		t.Setenv("SB_ANALYSIS_ANALYSIS__COMMENTS__FULL__"+k, v)
	}
	t.Setenv("SB_ANALYSIS_ANALYSIS__HISTORY__NEWEST_FIRST", "true")
	if c, err = Load(""); err != nil {
		t.Fatal(err)
	}
	full := CommentsFull{Enabled: true, Days: 14, Line: HistoryLine{DailyUSD: 3, TotalUSD: 20}}
	own := CommentsFull{Enabled: true, OwnPages: true, Days: 30}
	if c.Analysis.Comments.Full != full {
		t.Fatalf("%+v", c.Analysis.Comments.Full)
	}
	for name, x := range map[string]struct {
		full   CommentsFull
		newest bool
		ok     bool
	}{
		"both on":                 {full, true, true},
		"new comments alone":      {CommentsFull{Enabled: true, Days: 30}, false, true},
		"a line without the rest": {CommentsFull{Days: 30, Line: full.Line}, true, false},
		"a line without order":    {full, false, false},
		"no days":                 {CommentsFull{Enabled: true}, true, false},
		"a negative amount":       {CommentsFull{Days: 30, Line: HistoryLine{TotalUSD: -1}}, true, false},
		"own pages unheard of":    {own, true, false},
		"drawn ones sent again":   {CommentsFull{Enabled: true, Resend: true, Days: 30}, false, true},
		"sent again without it":   {CommentsFull{Resend: true, Days: 30}, false, false},
		"fetched without a look":  {CommentsFull{Enabled: true, Fetch: true, Days: 30}, false, false},
	} {
		c.Analysis.Comments.Full, c.Analysis.History.NewestFirst = x.full, x.newest
		if err := c.Analysis.Validate(); (err == nil) != x.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	c.Analysis.Clients.Enabled, c.Analysis.Comments.Full = true, own
	if err := c.Analysis.Validate(); err != nil {
		t.Errorf("own pages: %v", err)
	}
	c.Analysis.Comments.Full.Enabled = false
	if c.Analysis.Validate() == nil {
		t.Error("own pages pass without the set")
	}
	cm := &c.Analysis.Comments
	cm.AlwaysTop, cm.ShortHolds, cm.Pieces.Enabled, cm.Pieces.Check = 50, true, true, true
	cm.Full = CommentsFull{Enabled: true, Fetch: true, Days: 30}
	if err := c.Analysis.Validate(); err != nil {
		t.Errorf("fetched with the pieces' look: %v", err)
	}
	if cm.Full.Enabled = false; c.Analysis.Validate() == nil {
		t.Error("fetched without the set")
	}
}

// analysis.comments.read_leaves: off by default; the check needs the pieces'
// one (ClickHouse, the hour's rows), and drop also what is remembered of a
// comment that has left.
func TestReadLeaves(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if r := c.Analysis.Comments.ReadLeaves; r != (ReadLeaves{}) {
		t.Fatalf("not off by default: %+v", r)
	}
	for _, x := range []struct {
		r                    ReadLeaves
		check, drop, network bool
		ok                   bool
	}{
		{ReadLeaves{Check: true}, true, false, false, true},
		{ReadLeaves{Check: true}, false, false, true, false},
		{ReadLeaves{Check: true, Drop: true}, true, true, true, true},
		{ReadLeaves{Drop: true}, true, true, true, false},
		{ReadLeaves{Check: true, Drop: true}, true, false, true, false},
		{ReadLeaves{Check: true, Drop: true}, true, true, false, false},
	} {
		cc := *c
		cm := &cc.Analysis.Comments
		cm.AlwaysTop, cm.ShortHolds, cm.ReadLeaves = 50, true, x.r
		cm.Pieces.Enabled, cm.Pieces.Check, cm.Pieces.Drop = true, x.check, x.drop
		cc.Analysis.Audience.Enabled = x.network
		if err := cc.Validate(); (err == nil) != x.ok {
			t.Errorf("%+v: %v", x, err)
		}
	}
}

// analysis.comments.ranks: every comment by default; a limit leaves room for the
// top ones that are read.
func TestCommentRanks(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if r := c.Analysis.Comments.Ranks; r != (CommentRanks{Days: 35}) {
		t.Fatalf("not off by default: %+v", r)
	}
	for _, x := range []struct {
		top int
		r   CommentRanks
		ok  bool
	}{
		{50, CommentRanks{Keep: 100, Days: 35}, true},
		{50, CommentRanks{Keep: 50}, true},
		{50, CommentRanks{Keep: 49}, false},
		{50, CommentRanks{Keep: 100, Days: 6}, false},
		{50, CommentRanks{Keep: -1}, false},
		{0, CommentRanks{Keep: 100}, false},
		{0, CommentRanks{Days: 35}, true},
	} {
		cc := *c
		cc.Analysis.Comments.AlwaysTop, cc.Analysis.Comments.Ranks = x.top, x.r
		if err := cc.Validate(); (err == nil) != x.ok {
			t.Errorf("%+v: %v", x, err)
		}
	}
}

// The limit that counts posts only, and old posts' top comments waiting for
// room: both off by default, and only with comments that never wait in Kafka.
func TestBackpressureParts(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	base := c.Analysis.Backpressure
	if base.MaxWaitingPosts != 0 || base.ResumeWaitingPosts != 0 || base.HoldOldTop {
		t.Fatalf("not off by default: %+v", base)
	}
	for _, x := range []struct {
		hold         bool
		posts        int64
		max, resume  int64
		oldTop, fine bool
	}{
		{true, base.MaxQueuePosts, 500_000, 450_000, true, true},
		{true, base.MaxQueuePosts, 500_000, 0, false, true},
		{false, base.MaxQueuePosts, 0, 0, false, true},
		{false, base.MaxQueuePosts, 500_000, 450_000, false, false},
		{false, base.MaxQueuePosts, 0, 0, true, false},
		{true, 0, 500_000, 450_000, false, false},
		{true, base.MaxQueuePosts, 500_000, 500_000, false, false},
		{true, base.MaxQueuePosts, 500_000, -1, false, false},
		{true, base.MaxQueuePosts, -1, 0, false, false},
	} {
		cc := *c
		cc.Analysis.Comments.AlwaysTop = 50
		bp := &cc.Analysis.Backpressure
		bp.HoldComments, bp.MaxQueuePosts, bp.MaxWaitingPosts, bp.ResumeWaitingPosts, bp.HoldOldTop = x.hold, x.posts, x.max, x.resume, x.oldTop
		if err := cc.Validate(); (err == nil) != x.fine {
			t.Errorf("%+v: %v", x, err)
		}
	}
}

// analysis.ingest: one reader by default; several workers need the comments
// apart and a connection each beside the process's others.
func TestIngestReaders(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if in := c.Analysis.Ingest; in.CommentsApart || in.CommentWorkers != 1 {
		t.Fatalf("not off by default: %+v", in)
	}
	for _, x := range []struct {
		apart   bool
		workers int
		conns   int32
		fine    bool
	}{
		{false, 1, 4, true},
		{true, 1, 4, true},
		{true, 4, 8, true},
		{true, 4, 7, false},
		{true, 2, 4, false},
		{false, 2, 20, false},
		{true, 0, 20, false},
		{true, 16, 20, true},
		{true, 17, 40, false},
	} {
		cc := *c
		cc.Analysis.Ingest = AnalysisIngest{CommentsApart: x.apart, CommentWorkers: x.workers}
		cc.Analysis.Postgres.MaxConns = x.conns
		if err := cc.Validate(); (err == nil) != x.fine {
			t.Errorf("%+v: %v", x, err)
		}
	}
}

// analysis.comments.pieces: off by default; on, it needs the comments held
// (always_top) and their short records.
func TestReadBack(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if r := c.Analysis.Comments.ReadBack; r != (ReadBack{Below: 100_000}) {
		t.Fatalf("not off by default: %+v", r)
	}
	for _, x := range []struct {
		r     ReadBack
		check bool
		ok    bool
	}{
		{ReadBack{Since: "2027-01-31", Below: 1000}, true, true},
		{ReadBack{Since: "2027-01-31", Below: 1000}, false, false},
		{ReadBack{Since: "31.1.2027", Below: 1000}, true, false},
		{ReadBack{Since: "2027-01-31"}, true, false},
		{ReadBack{Since: "2027-01-31", Below: int(c.Analysis.Backpressure.MaxQueue)}, true, false},
	} {
		cc := *c
		cc.Analysis.Comments.AlwaysTop, cc.Analysis.Comments.ShortHolds, cc.Analysis.Comments.ReadBack = 50, true, x.r
		cc.Analysis.Comments.Pieces.Enabled, cc.Analysis.Comments.Pieces.Check = true, x.check
		if err := cc.Validate(); (err == nil) != x.ok {
			t.Errorf("%+v, check %v: %v", x.r, x.check, err)
		}
	}
}

// TestOldWaiting: off by default, and refused without what keeps the comments
// that must stay, or together with what puts such comments on the list.
func TestOldWaiting(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	def := OldWaiting{Pause: 10 * time.Second, RestFrom: 3*time.Hour + 15*time.Minute, RestUntil: 6*time.Hour + 30*time.Minute}
	if c.Analysis.Comments.OldWaiting != def {
		t.Fatalf("not off by default: %+v", c.Analysis.Comments.OldWaiting)
	}
	for name, x := range map[string]struct {
		change func(a *Analysis)
		fine   bool
	}{
		"off":                    {func(a *Analysis) { a.Comments.OldWaiting.Check, a.Comments.OldWaiting.SetAside = false, false }, true},
		"only counted":           {func(a *Analysis) { a.Comments.OldWaiting.SetAside = false }, true},
		"set aside":              {func(*Analysis) {}, true},
		"set aside, not counted": {func(a *Analysis) { a.Comments.OldWaiting.Check = false }, false},
		"no ClickHouse":          {func(a *Analysis) { a.Comments.Pieces.Check = false }, false},
		"brands not known":       {func(a *Analysis) { a.Comments.AlwaysBrand = false }, false},
		"names not known":        {func(a *Analysis) { a.Names.Enabled = false }, false},
		"comments aren't held":   {func(a *Analysis) { a.Backpressure.HoldComments = false }, false},
		"read back":              {func(a *Analysis) { a.Comments.ReadBack.Since = "2027-01-01" }, false},
		"counted, while read back": {func(a *Analysis) {
			a.Comments.OldWaiting.SetAside, a.Comments.ReadBack.Since = false, "2027-01-01"
		}, true},
		"a long pause":     {func(a *Analysis) { a.Comments.OldWaiting.Pause = time.Hour }, false},
		"no hours of rest": {func(a *Analysis) { a.Comments.OldWaiting.RestFrom, a.Comments.OldWaiting.RestUntil = 0, 0 }, true},
		"over midnight":    {func(a *Analysis) { a.Comments.OldWaiting.RestFrom = 22 * time.Hour }, false},
	} {
		cc := *c
		an := &cc.Analysis
		an.Comments.AlwaysTop, an.Comments.ShortHolds, an.Comments.Pieces.Enabled, an.Comments.Pieces.Check = 50, true, true, true
		an.Comments.AlwaysBrand, an.Names.Enabled, an.Backpressure.HoldComments = true, true, true
		an.Comments.OldWaiting.Check, an.Comments.OldWaiting.SetAside = true, true
		x.change(an)
		if err := cc.Validate(); (err == nil) != x.fine {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCommentPieces(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if p := c.Analysis.Comments.Pieces; p != (CommentPieces{Keep: 6 * time.Hour, RowsPerHour: 600_000_000}) {
		t.Fatalf("not all off by default: %+v", p)
	}
	for _, x := range []struct {
		top   int
		short bool
		ok    bool
	}{{50, true, true}, {50, false, false}, {0, true, false}} {
		cc := *c
		cc.Analysis.Comments.Pieces.Enabled = true
		cc.Analysis.Comments.AlwaysTop, cc.Analysis.Comments.ShortHolds = x.top, x.short
		if err := cc.Validate(); (err == nil) != x.ok {
			t.Errorf("%+v: %v", x, err)
		}
	}
	for _, x := range []struct {
		p  CommentPieces
		ok bool
	}{
		{CommentPieces{Enabled: true, Check: true, Drop: true, Keep: 6 * time.Hour, RowsPerHour: 1_000_000}, true},
		{CommentPieces{Check: true, Keep: 6 * time.Hour, RowsPerHour: 1_000_000}, false},
		{CommentPieces{Enabled: true, Drop: true, Keep: 6 * time.Hour, RowsPerHour: 1_000_000}, false},
		{CommentPieces{Enabled: true, Check: true, Keep: time.Minute, RowsPerHour: 1_000_000}, false},
		{CommentPieces{Enabled: true, Check: true, OldList: OldHolds{Check: true}, Keep: 6 * time.Hour, RowsPerHour: 1_000_000}, true},
		{CommentPieces{Enabled: true, Check: true, Drop: true, OldList: OldHolds{Check: true, Drop: true}, Keep: 6 * time.Hour, RowsPerHour: 1_000_000}, true},
		{CommentPieces{Enabled: true, OldList: OldHolds{Check: true}, Keep: 6 * time.Hour, RowsPerHour: 1_000_000}, false},
		{CommentPieces{Enabled: true, Check: true, OldList: OldHolds{Check: true, Drop: true}, Keep: 6 * time.Hour, RowsPerHour: 1_000_000}, false},
		{CommentPieces{Enabled: true, Check: true, Drop: true, OldList: OldHolds{Drop: true}, Keep: 6 * time.Hour, RowsPerHour: 1_000_000}, false},
		{CommentPieces{Enabled: true, Check: true, Keep: 6 * time.Hour, RowsPerHour: 1000}, false},
	} {
		cc := *c
		cc.Analysis.Comments.AlwaysTop, cc.Analysis.Comments.ShortHolds, cc.Analysis.Comments.Pieces = 50, true, x.p
		if err := cc.Validate(); (err == nil) != x.ok {
			t.Errorf("%+v: %v", x.p, err)
		}
	}
}
