package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestCommenter: what is known of the account of a profile picture. Its
// comments count whether read or held, one held and read since only once,
// its posts not; a Facebook code's go together with those of the other codes
// of its handle. Named only by a hand's link on a picture of its own;
// followed only while a list holds it.
func TestCommenter(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if err := s.EnsureFaces(ctx); errors.Is(err, ErrNoVector) {
		t.Skipf("no pgvector in the test database: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureMonths(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	read := func(author, page, kind string) string {
		t.Helper()
		n++
		id := fmt.Sprintf("tt:%s:%d", kind, n)
		exec(`INSERT INTO analysis.content_items (content_id, created_at, platform, kind, source_id, author_id, author_key, first_seen_at, last_seen_at)
			VALUES ($1, now(), 'tiktok', $2, $3, $4, convert_to($4, 'UTF8'), now(), now())`, id, kind, page, author)
		return id
	}
	held := func(author, page, id string, readSince bool) {
		t.Helper()
		if id == "" {
			n++
			id = fmt.Sprintf("tt:comment:%d", n)
		}
		exec(`INSERT INTO analysis.comment_holds (content_id, created_at, platform, post_id, source_id, author_key, observed_at, item, read_at)
			VALUES ($1, now(), 'tiktok', 'tt:post:1', $2, convert_to($3, 'UTF8'), now(), '{}', CASE WHEN $4 THEN now() END)`, id, page, author, readSince)
	}
	picture := func(account, owner, match string) {
		t.Helper()
		n++
		sha := fmt.Sprintf("%064d", n)
		exec(`INSERT INTO analysis.face_files (sha256, status, detector, embedder, width, height, frames, found, kept)
			VALUES ($1, 'checked', 'd', 'e', 1, 1, 1, 1, 1)`, sha)
		exec(`INSERT INTO analysis.face_media (sha256, media_id, platform, source_id, owner_content_id, kind) VALUES ($1, $1, 'tiktok', $2, $3, 'image')`, sha, account, owner)
		var person any
		if match != "" {
			person = n
			exec(`INSERT INTO analysis.persons (person_id, name) VALUES ($1, 'x')`, n)
		}
		exec(`INSERT INTO analysis.faces (sha256, idx, box, landmarks, score, yaw, roll, sharpness, quality, embedder, vector, crop_key, person_id, match)
			VALUES ($1, 0, '{0,0,1,1}', '{0,0,0,0,0,0,0,0,0,0}', 1, 0, 0, 1, 1, 'e', $2::halfvec, $1, $3, nullif($4, ''))`,
			sha, "["+strings.TrimSuffix(strings.Repeat("0.1,", FaceDims), ",")+"]", person, match)
	}
	check := func(what, account string, want Commenter) {
		t.Helper()
		got, err := s.Commenter(ctx, account, 10)
		if err != nil || got != want {
			t.Fatalf("%s: %+v (%v), want %+v", what, got, err, want)
		}
	}

	check("nothing known", "tt:account:1", Commenter{})
	check("no account", "", Commenter{})

	a := "tt:account:2"
	read(a, "tt:account:91", "comment")
	id := read(a, "tt:account:91", "reply")
	held(a, "tt:account:91", id, true) // held first, read since
	held(a, "tt:account:92", "", false)
	read(a, a, "post")
	read("tt:account:22", "tt:account:93", "comment") // somebody else
	check("comments read and held", a, Commenter{Comments: 3, Pages: 2})
	for range 20 {
		held(a, "tt:account:92", "", false)
	}
	check("counted up to the most asked for", a, Commenter{Comments: 10, Pages: 2})

	// Two codes of one Facebook handle, and one of another.
	for code, handle := range map[string]string{"pfbidA": "Some.One", "pfbidB": "some.one", "pfbidC": "other"} {
		exec(`INSERT INTO analysis.accounts (account_id, platform, handle) VALUES ($1, 'facebook', $2)`, "fb:account:"+code, handle)
		read("fb:account:"+code, "fb:account:"+code[5:]+"9", "comment")
	}
	check("a code", "fb:account:pfbidA", Commenter{Comments: 2, Pages: 2})
	check("a number, as fbs's topics name it", "fb:page:7", Commenter{})
	read("fb:account:7", "fb:account:9", "comment")
	check("a number, as fbs's topics name it", "fb:page:7", Commenter{Comments: 1, Pages: 1})

	picture("tt:account:3", "tt:account:3", "possible")
	picture("tt:account:3", "tt:post:5", "linked") // a named person in a post of theirs
	check("a suggestion only", "tt:account:3", Commenter{})
	picture("tt:account:3", "tt:account:3", "linked")
	check("named", "tt:account:3", Commenter{Named: true})

	exec(`INSERT INTO analysis.persons (person_id, name, account_id) VALUES (999, 'y', 'tt:account:6')`)
	check("a person was made from it", "tt:account:6", Commenter{Named: true})

	exec(`INSERT INTO analysis.portal_clients (client_id) VALUES ('org')`)
	exec(`INSERT INTO analysis.portal_sources (client_id, account_id, role, removed_at) VALUES ('org', 'tt:account:4', 'watched', NULL), ('org', 'tt:account:5', 'watched', now())`)
	check("followed", "tt:account:4", Commenter{Followed: true})
	check("no longer followed", "tt:account:5", Commenter{})
	exec(`INSERT INTO analysis.clients (client_id, name) VALUES ('c', 'c')`)
	exec(`INSERT INTO analysis.client_sources (client_id, source_id) VALUES ('c', 'tt:account:5')`)
	check("in our team's list", "tt:account:5", Commenter{Followed: true})

	for media, want := range map[string]bool{fmt.Sprintf("%064d", n): true, "none": false} {
		if got, err := s.HasFace(ctx, media); err != nil || got != want {
			t.Fatalf("a face of %s: %v (%v), want %v", media, got, err, want)
		}
	}
}
