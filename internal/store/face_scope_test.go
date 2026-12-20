package store

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// storeJob stores a file with one face of person p, carried by the media j.
func storeJob(t *testing.T, s *Store, p int, j core.MediaJob) string {
	t.Helper()
	testFileN++
	sha := fmt.Sprintf("%064x", testFileN)
	f := FaceFile{SHA256: sha, Status: FacesChecked, Detector: "yunet-2023mar", Embedder: "sface-2021dec", Width: 100, Height: 100,
		Frames: 1, Found: 1, Kept: 1}
	if _, err := s.StoreFaces(context.Background(), f, []StoredFace{{Box: [4]float32{1, 2, 3, 4}, Score: 0.9, Sharpness: 100, Quality: 0.5,
		Embedder: "sface-2021dec", Vector: personFace(p, testFileN*3), CropKey: sha + "/0.jpg"}}, j); err != nil {
		t.Fatal(err)
	}
	return sha
}

// TestFaceEntityMediaKinds: an entity's user acts on, and sees, a face only
// when one of its media is a post's or a comment's of one of the entity's
// sources (the master, 21 Dec). The source's own profile picture, a
// sound's cover and a media whose owner kind isn't known stay with our
// team; a post video's cover is a post's; the kind is the announced one,
// else the owner ID's.
func TestFaceEntityMediaKinds(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	const src = "tt:account:1"
	job := func(media, owner, kind, role string) core.MediaJob {
		return core.MediaJob{MediaID: media, OwnerContentID: owner, OwnerKind: kind, Platform: "tiktok", SourceID: src,
			Kind: "image", Role: role}
	}
	post := storeJob(t, s, 1, job("tt:media:post", "tt:post:1", "", "content")) // kind from the owner ID
	comment := storeJob(t, s, 2, job("tt:media:comment", "tt:comment:1", "comment", "attachment"))
	cover := storeJob(t, s, 3, job("tt:media:cover", "tt:post:2", "post", "cover"))
	picture := storeJob(t, s, 4, job("tt:media:pp", src, "account", "profile_picture"))
	sound := storeJob(t, s, 5, job("tt:media:sound", "tt:audio:1", "audio", "cover"))
	unknown := storeJob(t, s, 6, job("tt:media:x", "", "", "content"))
	// The same file as the source's profile picture and in one of its posts.
	both := storeJob(t, s, 7, job("tt:media:pp2", src, "account", "profile_picture"))
	if err := s.LinkFaceMedia(ctx, both, job("tt:media:post2", "tt:post:3", "post", "content")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ('acme', 'Acme')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.client_sources (client_id, source_id) VALUES ('acme', $1)`, src); err != nil {
		t.Fatal(err)
	}
	for media, want := range map[string]string{"tt:media:post": "post", "tt:media:comment": "comment", "tt:media:pp": "account",
		"tt:media:sound": "audio", "tt:media:x": ""} {
		var kind string
		if err := s.DB.QueryRow(ctx, `SELECT coalesce(owner_kind, '') FROM analysis.face_media WHERE media_id = $1`, media).Scan(&kind); err != nil || kind != want {
			t.Fatalf("%s: owner kind %q (%v), want %q", media, kind, err, want)
		}
	}

	user := FaceActor{ID: "u1", Role: FaceRoleEntity, Entity: "acme"}
	for _, c := range []struct {
		name string
		sha  string
		in   bool
	}{{"a post's picture", post, true}, {"a comment's picture", comment, true}, {"a post video's cover", cover, true},
		{"the source's profile picture", picture, false}, {"a sound's cover", sound, false}, {"an owner of no known kind", unknown, false},
		{"a profile picture also in a post", both, true}} {
		g, _, _ := groupOf(t, s, c.sha, 0)
		x, err := s.ShowFaces(ctx, user, g, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if seen := x.Faces == 1 && len(x.Crops) == 1; seen != c.in {
			t.Fatalf("%s: the entity's user sees %+v, want seen %v", c.name, x, c.in)
		}
		_, err = act(t, s, FaceAction{Kind: FaceActNotFace, Face: faceID(t, s, c.sha), Actor: user})
		switch {
		case c.in && err != nil:
			t.Fatalf("%s: %v, want done", c.name, err)
		case !c.in && !errors.Is(err, ErrFaceOutOfScope):
			t.Fatalf("%s: %v, want refused as out of scope", c.name, err)
		case !c.in:
			// Our team acts on it.
			mustAct(t, s, FaceAction{Kind: FaceActNotFace, Face: faceID(t, s, c.sha)})
		}
	}
	if !errors.Is(ErrFaceOutOfScope, ErrFaceAction) {
		t.Fatal("out of scope isn't a refusal")
	}
}

// TestFaceMediaOwnerKindBackfill: the migration gives the media stored
// before it the owner ID's kind; an owner ID that doesn't read so leaves
// it empty (our team's only). Nothing is deleted.
func TestFaceMediaOwnerKindBackfill(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	for {
		var version int
		if err := s.DB.QueryRow(ctx, `SELECT max(version_id) FROM `+VersionTable+` WHERE is_applied`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		if version <= 36 {
			break
		}
		if err := MigrateDown(ctx, s.DB); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_files (sha256, status) VALUES ('f1', 'checked');
		INSERT INTO analysis.face_media (sha256, media_id, platform, source_id, owner_content_id, kind) VALUES
			('f1', 'a', 'tiktok', 'tt:account:1', 'tt:post:1', 'image'),
			('f1', 'b', 'tiktok', 'tt:account:1', 'tt:comment:1:2', 'image'),
			('f1', 'c', 'facebook', 'fb:page:3', 'fb:page:3', 'cover'),
			('f1', 'd', 'tiktok', 'tt:account:1', NULL, 'image'),
			('f1', 'e', 'tiktok', 'tt:account:1', 'odd', 'image'),
			('f1', 'f', 'tiktok', 'tt:account:1', 'tt::1', 'image')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, s.DB); err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB.Query(ctx, `SELECT media_id, coalesce(owner_kind, '') FROM analysis.face_media ORDER BY media_id`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			t.Fatal(err)
		}
		got[id] = kind
	}
	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	want := map[string]string{"a": "post", "b": "comment", "c": "page", "d": "", "e": "", "f": ""}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("owner kinds %v, want %v", got, want)
	}
}
