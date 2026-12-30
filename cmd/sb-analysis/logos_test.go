package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/logos"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// stored are files by their key; one that isn't there is gone.
type stored map[string][]byte

func (s stored) Fetch(_ context.Context, _, key string, _ int64, dst io.Writer) (int64, error) {
	b, ok := s[key]
	if !ok {
		return 0, media.ErrGone
	}
	n, err := dst.Write(b)
	return int64(n), err
}

func plainJPEG(t *testing.T, grey uint8) []byte {
	t.Helper()
	m := image.NewGray(image.Rect(0, 0, 400, 200))
	for i := range m.Pix {
		m.Pix[i] = grey
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// TestLogos: the test from the drawing of its pictures to a person's marks.
// Every page's pictures are of one grey, and the stand-in for the logo
// finder tells a page's logo by it.
func TestLogos(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(db, time.UTC)
	a := &app.App{Cfg: cfg, Store: st, Pipeline: &pipeline.Pipeline{Cfg: cfg.Analysis, Store: st}}
	files := stored{}
	add := func(id, owner, platform, page, kind, role string, grey uint8) {
		t.Helper()
		if _, err := db.Exec(ctx, `INSERT INTO analysis.media_jobs (media_id, owner_content_id, platform, source_id, kind, role, bucket, key, ack_format, state)
			VALUES ($1, $2, $3, $4, $5, $6, 'b', $1, 'contract', 'done')`, id, owner, platform, page, kind, role); err != nil {
			t.Fatal(err)
		}
		if grey > 0 {
			files[id] = plainJPEG(t, grey)
		}
	}
	for p, platform := range []string{"facebook", "tiktok"} {
		for i := range 5 { // each of its own page
			add(fmt.Sprint(platform, "-single-", i), fmt.Sprint(platform, ":post:", i), platform, fmt.Sprint(platform, ":page:", i), "image", "media", uint8(20+10*i+100*p))
		}
		for i := range 30 { // a page with many
			add(fmt.Sprint(platform, "-page-", i), fmt.Sprint(platform, ":post:p", i), platform, platform+":page:many", "image", "media", uint8(80+100*p))
		}
		// None of these is ever drawn.
		add(platform+"-comment", platform+":comment:1", platform, platform+":page:1", "image", "media", 1)
		add(platform+"-own", platform+":account:1", platform, platform+":page:1", "image", "profile_picture", 1)
		add(platform+"-cover", platform+":post:1", platform, platform+":page:1", "image", "thumbnail", 1)
	}
	// Half of the page with many was read already: those that still wait for
	// the paid reading come first.
	if _, err := db.Exec(ctx, `UPDATE analysis.media_jobs SET state = 'pending' WHERE media_id ~ '-single-|-page-(1[4-9]|2.)$'`); err != nil {
		t.Fatal(err)
	}
	delete(files, "facebook-single-0")
	files["tiktok-single-0"] = []byte("no picture")
	// One was read, and a logo named in it.
	if _, err := db.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, platform, kind, analyzed_at, provider, model, prompt_version, taxonomy_version, logos, result)
		SELECT media_id, platform, kind, now(), 'p', 'm', 'p5', 't1', '[{"name":"X"}]', '{}' FROM analysis.media_jobs WHERE media_id LIKE '%-page-%'`); err != nil {
		t.Fatal(err)
	}

	var asked, broken atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return
		}
		n := asked.Add(1)
		if n == 3 && broken.Add(1) == 1 {
			http.Error(w, "away", http.StatusInternalServerError)
			return
		}
		m, err := jpeg.Decode(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		grey := color.GrayModel.Convert(m.At(9, 9)).(color.Gray).Y
		logo, other := make([]float32, 400), make([]float32, 400)
		logo[int(grey)/10], other[100+n] = 1, 1
		var crop bytes.Buffer
		_ = jpeg.Encode(&crop, image.NewGray(image.Rect(0, 0, 8, 8)), nil)
		var out logos.Result
		out.Finder, out.Embedder, out.Width, out.Height = "f", "e", 400, 200
		out.Millis.Find, out.Millis.Embed = 8000, 600
		out.Places = []logos.Place{{Box: [4]float32{40, 20, 100, 50}, Score: 0.4, Vector: logo, Crop: crop.Bytes()}, {Box: [4]float32{200, 100, 20, 20}, Score: 0.07, Vector: other, Crop: crop.Bytes()}}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	c := app.LogoTrial{Run: "1", Sample: store.LogoSample{Since: time.Now().Add(-time.Hour), Any: 4, Pages: 1, PerPage: 3, Seed: 1}, Copies: 6,
		Server: &logos.Client{URL: srv.URL}, Files: files, Wait: 10 * time.Second}
	if err := a.TryLogos(ctx, c); err != nil {
		t.Fatal(err)
	}
	var strangers int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM analysis.logo_trial_pictures WHERE media_id ~ '(comment|own|cover)$'`).Scan(&strangers); err != nil || strangers > 0 {
		t.Fatalf("%d pictures of comments, accounts or covers were drawn (%v)", strangers, err)
	}
	var read int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM analysis.logo_trial_pictures p JOIN analysis.media_jobs m USING (media_id)
		WHERE p.part = 'page' AND p.state = 'done' AND m.state = 'done'`).Scan(&read); err != nil || read > 0 {
		t.Fatalf("%d pictures read already were taken before the waiting ones (%v)", read, err)
	}
	// The same name again asks for nothing.
	before := asked.Load()
	if err := a.TryLogos(ctx, c); err != nil || asked.Load() != before {
		t.Fatalf("a finished test asked the finder again: %d more (%v)", asked.Load()-before, err)
	}
	tr, err := loadLogoTrial(ctx, st, "1", 0.65)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := tr.report(&b); err != nil {
		t.Fatal(err)
	}
	report := b.String()
	for _, want := range []string{
		`test "1": 14 pictures looked at (facebook 7, tiktok 7)`, "0 still waiting",
		"finding the places 8.0 s a picture (slowest 8.0), a fingerprint 0.30 s",
		"0.06       28         2.0", "0.10       14         1.0",
		"On the page for a person: 6 pictures",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s", want, report)
		}
	}
	if len(tr.groups) != 2 || tr.over(tr.groups[0]) < 3 || tr.over(tr.groups[1]) < 3 {
		t.Fatalf("groups %v:\n%s", tr.groups, report)
	}
	if strings.Contains(report, "facebook-") || strings.Contains(report, ":page:") {
		t.Errorf("the report names a picture or a page:\n%s", report)
	}

	b.Reset()
	if n, g, err := tr.page(&b); err != nil || n != 6 || g != 2 {
		t.Fatal(n, g, err)
	}
	page := b.String()
	for _, not := range []string{"facebook", "tiktok", ":page:", ":post:", "http://", "https://", "url("} {
		if strings.Contains(regexp.MustCompile(`base64,[^"]+|sha256-[^"]+`).ReplaceAllString(page, ""), not) {
			t.Errorf("the page holds %q", not)
		}
	}
	if !strings.Contains(page, `style="left:10.00%;top:10.00%;width:25.00%;height:25.00%"`) {
		t.Error("a box isn't where it was found")
	}

	b.Reset()
	if err := tr.score(&b, tr.code()+" 1.1+0 2.1+1 3+0 g1s g2m"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"3 of 6 pictures, 2 of them with a logo; 3 logos in all, 1 of them without a box",
		"0.06        2 ( 67 %)                           2 (100 %)                      1.3",
		"0.10        2 ( 67 %)                           2 (100 %)                      0.3",
		"2 of 2 looked at: 1 hold one logo, 1 several, 0 no logo",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("the score lacks %q:\n%s", want, b.String())
		}
	}
	for _, bad := range []string{"", "L000000 1+0", tr.code(), tr.code() + " 1", tr.code() + " 1+9", tr.code() + " 7+0", tr.code() + " 1.3+0", tr.code() + " 1.1.1+0", tr.code() + " 1+0 1+0", tr.code() + " g3s", tr.code() + " g1x", tr.code() + " x"} {
		if err := tr.score(io.Discard, bad); err == nil {
			t.Errorf("marks %q taken", bad)
		}
	}

	// A picture's rows go with its file's.
	if _, err := db.Exec(ctx, `DELETE FROM analysis.media_jobs WHERE media_id = 'tiktok-single-1'`); err != nil {
		t.Fatal(err)
	}
	if n, err := st.ClearLogoTrial(ctx, "1"); err != nil || n == 0 {
		t.Fatal(n, err)
	}
	var left int
	if err := db.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.logo_trial_places) + (SELECT count(*) FROM analysis.logo_trial_pictures)`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d rows left after clear (%v)", left, err)
	}
}

func TestParseQuiet(t *testing.T) {
	if f, to, err := parseQuiet("03:30-09:00"); err != nil || f != 210 || to != 540 {
		t.Fatal(f, to, err)
	}
	if f, to, err := parseQuiet(""); err != nil || f != to {
		t.Fatal(f, to, err)
	}
	for _, bad := range []string{"3", "03:30", "03:30-25:00"} {
		if _, _, err := parseQuiet(bad); err == nil {
			t.Errorf("%q taken", bad)
		}
	}
}
