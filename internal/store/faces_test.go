package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// facesStore is a test store with analysis.faces, or a skip without
// pgvector.
func facesStore(t *testing.T) *Store {
	t.Helper()
	s := testStore(t)
	if err := s.EnsureFaces(context.Background()); errors.Is(err, ErrNoVector) {
		t.Skipf("no pgvector in the test database: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	return s
}

func testVector(seed float32) []float32 {
	v := make([]float32, FaceDims)
	v[0] = seed
	v[1] = 1 - seed
	return v
}

func testFaces(sha string, n int) (FaceFile, []StoredFace) {
	f := FaceFile{SHA256: sha, Status: FacesChecked, Detector: "yunet-2023mar", Embedder: "sface-2021dec",
		Width: 800, Height: 600, Frames: 1, Found: n + 1, Kept: n, Small: 1}
	var out []StoredFace
	for i := 0; i < n; i++ {
		out = append(out, StoredFace{Index: i, Box: [4]float32{10, 20, 80, 100},
			Landmarks: [5][2]float32{{30, 50}, {60, 50}, {45, 70}, {35, 90}, {55, 90}},
			Score:     0.93, Yaw: -0.06, Roll: 1, Sharpness: 600, Quality: 0.8, Embedder: "sface-2021dec",
			Vector: testVector(float32(i) / 10), CropKey: sha + "/" + string(rune('0'+i)) + ".jpg"})
	}
	return f, out
}

func faceJob(media, owner, source string) core.MediaJob {
	return core.MediaJob{MediaID: media, OwnerContentID: owner, Platform: "facebook", SourceID: source, Kind: "comment_photo"}
}

// TestStoreFaces: a file's faces are kept once, with their vectors; the
// same file under another media is only linked. Setting up again changes
// nothing, and the migrations still go down and up.
func TestStoreFaces(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	if err := s.EnsureFaces(ctx); err != nil {
		t.Fatalf("set up again: %v", err)
	}
	sha := strings.Repeat("ab", 32)
	if ok, err := s.FacesChecked(ctx, sha); err != nil || ok {
		t.Fatalf("checked before: %v %v", ok, err)
	}
	f, faces := testFaces(sha, 2)
	stored, err := s.StoreFaces(ctx, f, faces, faceJob("m1", "fb:comment:1", "fb:page:1"))
	if err != nil || !stored {
		t.Fatalf("store: %v %v", stored, err)
	}
	if ok, err := s.FacesChecked(ctx, sha); err != nil || !ok {
		t.Fatalf("checked after: %v %v", ok, err)
	}
	// The same file again, under another media ID (a repost): linked only.
	stored, err = s.StoreFaces(ctx, f, faces, faceJob("m2", "fb:comment:2", "fb:page:2"))
	if err != nil || stored {
		t.Fatalf("store again: %v %v", stored, err)
	}
	if err := s.LinkFaceMedia(ctx, sha, faceJob("m3", "", "")); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE sha256 = $1`, sha); n != 2 {
		t.Fatalf("faces %d, want 2", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_media WHERE sha256 = $1`, sha); n != 3 {
		t.Fatalf("links %d, want 3", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_media WHERE media_id = 'm3' AND source_id IS NULL AND owner_content_id IS NULL`); n != 1 {
		t.Fatal("empty source and owner not stored as NULL")
	}
	var dims, marks, kept, small int
	var frame *int64
	var first float32
	if err := s.DB.QueryRow(ctx, `SELECT vector_dims(vector), array_length(landmarks, 1), frame_ms, (vector::real[])[2]
		FROM analysis.faces WHERE sha256 = $1 AND idx = 1`, sha).Scan(&dims, &marks, &frame, &first); err != nil {
		t.Fatal(err)
	}
	if dims != FaceDims || marks != 10 || frame != nil || first < 0.89 || first > 0.91 {
		t.Fatalf("face: %d dims, %d landmark values, frame %v, vector[1] %v", dims, marks, frame, first)
	}
	if err := s.DB.QueryRow(ctx, `SELECT kept, small FROM analysis.face_files WHERE sha256 = $1`, sha).Scan(&kept, &small); err != nil || kept != 2 || small != 1 {
		t.Fatalf("file counts: kept %d small %d %v", kept, small, err)
	}
	// A file the server can't read: kept as looked at, with no faces.
	bad := strings.Repeat("cd", 32)
	if _, err := s.StoreFaces(ctx, FaceFile{SHA256: bad, Status: FacesUnreadable}, nil, faceJob("m4", "", "")); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.FacesChecked(ctx, bad); !ok {
		t.Fatal("unreadable file not kept as looked at")
	}
	// A vector of the wrong length is refused, and nothing is kept.
	other := strings.Repeat("ef", 32)
	f2, faces2 := testFaces(other, 1)
	faces2[0].Vector = faces2[0].Vector[:10]
	if _, err := s.StoreFaces(ctx, f2, faces2, faceJob("m5", "", "")); err == nil {
		t.Fatal("short vector accepted")
	}
	if ok, _ := s.FacesChecked(ctx, other); ok {
		t.Fatal("a refused file was kept")
	}
	if err := MigrateDown(ctx, s.DB); err != nil {
		t.Fatalf("down with analysis.faces: %v", err)
	}
	if err := Migrate(ctx, s.DB); err != nil {
		t.Fatal(err)
	}
}

// TestEraseFaces: an erasure in apply mode unlinks the subject's media; a
// file no other media carries goes with its faces, and its crops wait to
// be deleted. A file someone else's media carries stays. Record mode
// changes nothing.
func TestEraseFaces(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)
	x := comment("fb:comment:1", "صورة", at, "author-x")
	y := comment("fb:comment:2", "صورة", at, "author-y")
	if _, err := s.Ingest(ctx, []*core.Item{x, y}, plan); err != nil {
		t.Fatal(err)
	}
	own, shared, page := strings.Repeat("01", 32), strings.Repeat("02", 32), strings.Repeat("03", 32)
	for _, c := range []struct {
		sha string
		job core.MediaJob
	}{
		{own, faceJob("mx1", x.ContentID, "fb:page:1")},
		{shared, faceJob("mx2", x.ContentID, "fb:page:1")},
		{shared, faceJob("my1", y.ContentID, "fb:page:1")},
		{page, faceJob("mp1", "fb:post:9", "fb:page:9")},
	} {
		f, faces := testFaces(c.sha, 2)
		if _, err := s.StoreFaces(ctx, f, faces, c.job); err != nil {
			t.Fatal(err)
		}
	}

	// Record mode: nothing goes.
	s.ErasureMode = config.ErasureRecord
	if _, err := s.Erase(ctx, core.Erasure{RequestID: "r0", Subject: "author", AuthorKey: []byte("author-x")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_media`); n != 4 {
		t.Fatalf("record mode: %d links left, want 4", n)
	}

	s.ErasureMode = config.ErasureApply
	stats, err := s.Erase(ctx, core.Erasure{RequestID: "r1", Subject: "author", AuthorKey: []byte("author-x")}, "analysis")
	if err != nil {
		t.Fatal(err)
	}
	if stats["face_links"] != 2 || stats["face_files"] != 1 || stats["faces"] != 2 {
		t.Fatalf("stats %v", stats)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_files WHERE sha256 = $1`, own); n != 0 {
		t.Fatal("the erased author's own file remains")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE sha256 = $1`, own); n != 0 {
		t.Fatal("its faces remain")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE sha256 = $1`, shared); n != 2 {
		t.Fatal("a file another author's media carries lost its faces")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_media WHERE media_id IN ('mx1', 'mx2')`); n != 0 {
		t.Fatal("the erased author's links remain")
	}
	keys, err := s.FaceCropDeletes(ctx, 10)
	if err != nil || len(keys) != 2 || !strings.HasPrefix(keys[0], own+"/") || !strings.HasPrefix(keys[1], own+"/") {
		t.Fatalf("crops to delete %v %v", keys, err)
	}

	// A source erasure: its media's files go.
	stats, err = s.Erase(ctx, core.Erasure{RequestID: "r2", Subject: "source", SourceID: "fb:page:9"}, "analysis")
	if err != nil || stats["face_files"] != 1 {
		t.Fatalf("source: %v %v", stats, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_files WHERE sha256 = $1`, page); n != 0 {
		t.Fatal("the erased source's file remains")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_crop_deletes`); n != 4 {
		t.Fatalf("crops to delete %d, want 4", n)
	}

	// Deleting them: a failure is tried again after the others.
	keys, _ = s.FaceCropDeletes(ctx, 10)
	if err := s.FaceCropDeleteFailed(ctx, keys[0]); err != nil {
		t.Fatal(err)
	}
	if err := s.FaceCropsDeleted(ctx, keys[1:3]); err != nil {
		t.Fatal(err)
	}
	left, _ := s.FaceCropDeletes(ctx, 10)
	if len(left) != 2 || left[1] != keys[0] {
		t.Fatalf("left %v, want %s last", left, keys[0])
	}
}
