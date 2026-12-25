package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// The benchmark reads a directory's images only, and prints timings and
// counts; an image the server can't read is counted, not fatal.
func TestFacesBench(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"a.jpg": "face", "b.PNG": "none", "c.webp": "broken", "notes.txt": "skip me"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	imgs, err := readImages(dir)
	if err != nil || len(imgs) != 3 {
		t.Fatalf("%d images (%v)", len(imgs), err)
	}

	vec := make([]float32, faces.Dims)
	vec[0] = 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		res := map[string]any{"detector": faces.Detector, "embedder": faces.Embedder, "width": 640, "height": 480,
			"skipped": map[string]int{"small": 1}, "ms": map[string]float64{"decode": 2, "detect": 10, "embed": 8}}
		switch string(b) {
		case "face":
			res["found"] = 2
			res["faces"] = []map[string]any{{"box": []float32{10, 10, 80, 90}, "score": 0.95, "yaw": -0.1, "sharpness": 300,
				"vector": vec, "crop": []byte{0xFF, 0xD8, 0xFF}}}
		case "none":
			res["found"], res["skipped"] = 0, map[string]int{}
		default:
			w.WriteHeader(http.StatusUnsupportedMediaType)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not an image"})
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	}))
	defer srv.Close()
	c := faces.New(config.AnalysisFaces{URL: srv.URL, Timeout: 5 * time.Second, MinFacePx: 40, MinScore: 0.8, MaxYaw: 0.45,
		MaxFaces: 30, DetectMaxSide: 1280, CropQuality: 90})
	b := benchFaces(context.Background(), c, imgs, 2, 2)
	if b.requests != 6 || b.unreadable != 2 || len(b.latency) != 4 || b.found != 4 || b.kept != 2 || b.small != 2 {
		t.Fatalf("bench %+v", b)
	}
	out := b.report()
	for _, want := range []string{"images 3, requests 6 (ok 4, unreadable 2, refused 0, failed 0)", "faces per image: found 1.00, kept 0.50",
		"small 2", "short side px 80 / 80 / 80", "score 0.950 / 0.950 / 0.950", "|yaw| 0.100"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if pct([]float64{1, 2, 3, 4, 5}, 0.5) != 3 || pct([]float64{1, 2, 3, 4, 5}, 0.95) != 5 {
		t.Error("pct")
	}
}

// TestFaceActionFlags: each action's flags make its action, as our team,
// with a new id unless one is given; --by is required, and erase-person
// needs --yes-delete.
func TestFaceActionFlags(t *testing.T) {
	parse := func(sub string, args ...string) (store.FaceAction, error) {
		fs := flag.NewFlagSet(sub, flag.ContinueOnError)
		read, err := faceActionFlags(sub, fs, args)
		if err != nil {
			return store.FaceAction{}, err
		}
		if err := fs.Parse(args); err != nil {
			return store.FaceAction{}, err
		}
		return read()
	}
	a, err := parse("move", "--face", "7", "--new", "--by", "Sara", "--note", "not them")
	if err != nil || a.Kind != store.FaceActMove || a.Face != 7 || !a.NewGroup || a.Actor.ID != "Sara" || a.Actor.Role != store.FaceRoleTeam ||
		a.Note != "not them" || !strings.HasPrefix(a.ID, "cli:") {
		t.Fatalf("move: %+v %v", a, err)
	}
	b, _ := parse("move", "--face", "7", "--new", "--by", "Sara")
	if b.ID == a.ID {
		t.Fatal("two actions got the same id")
	}
	if a, err := parse("undo", "--action", "cli:ab", "--by", "Sara", "--id", "mine"); err != nil || a.Undo != "cli:ab" || a.ID != "mine" {
		t.Fatalf("undo: %+v %v", a, err)
	}
	if a, err := parse("seed", "--account", "fb:page:7", "--name", "Page Owner", "--by", "Sara"); err != nil || a.Kind != store.FaceActSeed ||
		a.Account != "fb:page:7" || a.Name != "Page Owner" {
		t.Fatalf("seed: %+v %v", a, err)
	}
	if a, err := parse("move", "--face", "7", "--from-person", "3", "--into-person", "4", "--by", "Sara"); err != nil ||
		a.FromPerson != 3 || a.IntoPerson != 4 || a.FromGroup != 0 {
		t.Fatalf("move to a person: %+v %v", a, err)
	}
	if a, err := parse("merge-persons", "--person", "3", "--into-person", "4", "--by", "Sara"); err != nil ||
		a.Kind != store.FaceActMergePersons || a.Person != 3 || a.IntoPerson != 4 {
		t.Fatalf("merge-persons: %+v %v", a, err)
	}
	if a, err := parse("define", "--face", "7", "--name", "Page Owner", "--account", "fb:page:7", "--by", "Sara"); err != nil ||
		a.Kind != store.FaceActDefine || a.Face != 7 || a.Account != "fb:page:7" {
		t.Fatalf("define with a seed: %+v %v", a, err)
	}
	if _, err := parse("link", "--group", "1", "--person", "2"); err == nil {
		t.Fatal("an action without --by was taken")
	}
	if _, err := parse("erase-person", "--person", "2", "--by", "Sara"); err == nil {
		t.Fatal("erase-person without --yes-delete was taken")
	}
	if a, err := parse("erase-person", "--person", "2", "--by", "Sara", "--yes-delete"); err != nil || a.Kind != store.FaceActErasePerson {
		t.Fatalf("erase-person: %+v %v", a, err)
	}
	if _, err := parse("explode", "--by", "Sara"); err == nil {
		t.Fatal("an unknown action was taken")
	}
}

// TestCalibrationReport: the rates, each setting at its step, and a
// recommendation only with enough pairs.
func TestCalibrationReport(t *testing.T) {
	m := config.AnalysisFaces{VideoSame: 0.6, Match: config.FaceMatch{Possible: 0.40, Link: 0.50, Join: 0.45, JoinOne: 0.70, Merge: 0.55}}
	if out := calibrationReport(store.FaceCalibration{}, m); !strings.Contains(out, "No faces yet") {
		t.Fatal(out)
	}
	c := store.FaceCalibration{Embedder: "sface-2021dec", Persons: 2, Same: 4, Different: 7, Hard: 1, SameMedian: 0.99}
	for i := 0; i <= 24; i++ {
		c.Rates = append(c.Rates, store.FaceThresholdRate{Threshold: float32(0.2 + 0.025*float64(i))})
	}
	out := calibrationReport(c, m)
	for _, want := range []string{"Faces of embedder sface-2021dec: 2 known people", "4 of the same person; 7 of different people (1 of them",
		"same person 0.990", "possible 0.400\n", "0.450  ", "join 0.450\n", "join_one 0.700\n", "link 0.500\n", "merge 0.550\n", "video_same 0.600\n", "Not enough pairs"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	c.Enough, c.Possible, c.Link = true, 0.375, 0
	out = calibrationReport(c, m)
	for _, want := range []string{"Recommended possible: 0.375", "Recommended link: none", "Nothing was changed"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
