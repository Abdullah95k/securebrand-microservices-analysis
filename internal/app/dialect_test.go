package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/dialect"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestLoadDialect (D-101 L2b): the ingest role loads the kept model it is
// given; without one, a missing one, one over max_model_mib or an
// unreadable one, it labels languages by their letters and Arabic as "ar".
func TestLoadDialect(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("Asia/Baghdad")
	st := store.New(db, loc)
	tr, err := dialect.NewTrainer(4, 1, 16)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		tr.Add("شلونك شكو ماكو عيني", dialect.Iraqi)
		tr.Add("كيف حالك شو في يا زلمة", dialect.Levantine)
	}
	m, err := tr.Model()
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	save := func(model []byte) int64 {
		id, err := st.SaveDialectModel(ctx, store.DialectModel{Source: "test", WindowStart: time.Now(), WindowEnd: time.Now(),
			Kinds: []string{"comment"}, Classes: m.Classes, MaxN: 4, MinDF: 1, Bits: 16, Temperature: 1, Features: m.Features(),
			Trained: []byte(`{}`), Evaluation: []byte(`{}`), Model: model})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	good, bad := save(b), save(b[:len(b)-3])
	c := config.AnalysisDialect{Enabled: true, MinConfidence: 0.6, MaxModelMiB: 128}

	label := func(d *dialect.Detector, text string) string {
		return dialect.ValueName(dialectLabel(d)(text))
	}
	for _, tc := range []struct {
		name  string
		id    int64
		max   int
		model bool
	}{
		{"none", 0, 128, false},
		{"missing", good + 100, 128, false},
		{"too big", good, 0, false},
		{"unreadable", bad, 128, false},
		{"loaded", good, 128, true},
	} {
		c.ModelID, c.MaxModelMiB = tc.id, tc.max
		d, err := loadDialect(ctx, st, c)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if (d.Model != nil) != tc.model || d.MinConfidence != 0.6 {
			t.Fatalf("%s: model %v, min confidence %v", tc.name, d.Model != nil, d.MinConfidence)
		}
		wantID, wantArabic := 0.0, "ar"
		if tc.model {
			wantID, wantArabic = float64(good), dialect.Iraqi
		}
		if got := testutil.ToFloat64(ametrics.DialectModelID); got != wantID {
			t.Fatalf("%s: model id gauge %v, want %v", tc.name, got, wantID)
		}
		if got := label(d, "شلونك عيني شكو"); got != wantArabic {
			t.Fatalf("%s: Arabic labelled %q, want %q", tc.name, got, wantArabic)
		}
		if got := label(d, "سڵاو چۆنی باشی"); got != dialect.Sorani {
			t.Fatalf("%s: Sorani labelled %q", tc.name, got)
		}
		if got := label(d, "😀 https://x.y"); got != "none" {
			t.Fatalf("%s: no words labelled %q", tc.name, got)
		}
	}
	if got := testutil.ToFloat64(ametrics.DialectModelBytes); got != float64(m.Bytes()) {
		t.Fatalf("model bytes gauge %v, want %d", got, m.Bytes())
	}

	// A database error stops the role.
	db.Close()
	c.ModelID = good
	if _, err := loadDialect(ctx, st, c); err == nil || !strings.Contains(err.Error(), "dialect model") {
		t.Fatalf("closed database: %v", err)
	}
}
