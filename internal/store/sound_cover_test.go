package store

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// migrateTo takes the database down, or up, to a migration.
func migrateTo(t *testing.T, s *Store, version int64) {
	t.Helper()
	p, db, err := provider(s.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := p.DownTo(context.Background(), version); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(context.Background(), version); err != nil {
		t.Fatal(err)
	}
}

// mediaRows are a media item's rows in the three tables that keep its
// account, and the account in each.
func mediaRows(t *testing.T, s *Store, id string) (rows map[string]map[string]any, accounts map[string]any) {
	t.Helper()
	rows, accounts = map[string]map[string]any{}, map[string]any{}
	for _, tb := range []string{"media_jobs", "media_analyses", "face_media"} {
		var b []byte
		if err := s.DB.QueryRow(context.Background(), `SELECT to_jsonb(x) FROM analysis.`+tb+` x WHERE media_id = $1`, id).Scan(&b); err != nil {
			t.Fatalf("%s %s: %v", tb, id, err)
		}
		m := map[string]any{}
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		accounts[tb] = m["source_id"]
		delete(m, "source_id")
		rows[tb] = m
	}
	return rows, accounts
}

// TestSoundCoverAccountsEmptied: migration 00047 empties the account of the
// TikTok sounds' covers stored before it, which named the author of a post
// that used the sound, and changes nothing else. A profile picture and a
// post's cover of the same account, and another platform's sound, keep
// theirs. Erasing that account then leaves the sound's cover alone, as it
// does one that arrives without an account.
func TestSoundCoverAccountsEmptied(t *testing.T) {
	s := applyStore(t)
	ctx := context.Background()
	migrateTo(t, s, 46)

	job := func(id, platform, owner, account, role string) core.MediaJob {
		return core.MediaJob{MediaID: id, OwnerContentID: owner, SourceID: account, Platform: platform, Kind: "image", Role: role,
			Bucket: "b", Key: id, AckFormat: core.AckContract}
	}
	store := func(p int, j core.MediaJob) {
		t.Helper()
		if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&j}, ContractConsumer); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishMedia(ctx, MediaResult{Job: j, Consumer: ContractConsumer, Result: core.MediaResult{Description: "وجه"},
			Prov: core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: time.Now()}}); err != nil {
			t.Fatal(err)
		}
		storeJob(t, s, p, j)
	}
	const cover, late = "tt:media:cover", "tt:media:late"
	store(1, job(cover, "tiktok", "tt:audio:7", erSubject, "cover"))
	kept := map[string]string{"tt:media:avatar": erSubject, "tt:media:post": erSubject, "ig:media:sound": "ig:account:5"}
	store(2, job("tt:media:avatar", "tiktok", erSubject, erSubject, "profile_picture"))
	store(3, job("tt:media:post", "tiktok", "tt:post:1", erSubject, "cover"))
	store(4, job("ig:media:sound", "instagram", "ig:audio:7", "ig:account:5", "cover"))
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	if ps := takeMediaPubs(t, s); lastPub(ps, topics.AnalysisMediaFaces, cover) == nil {
		t.Fatal("the cover's faces weren't published before the migration")
	}
	before := map[string]map[string]map[string]any{}
	for _, id := range []string{cover, "tt:media:avatar", "tt:media:post", "ig:media:sound"} {
		before[id], _ = mediaRows(t, s, id)
	}

	if err := Migrate(ctx, s.DB); err != nil {
		t.Fatal(err)
	}
	for id, was := range before {
		rows, accounts := mediaRows(t, s, id)
		if !reflect.DeepEqual(rows, was) {
			t.Errorf("%s changed beside its account:\n%v\n%v", id, was, rows)
		}
		for tb, a := range accounts {
			if want, ok := kept[id]; ok && a != want || !ok && a != nil {
				t.Errorf("%s in %s: account %v", id, tb, a)
			}
		}
	}
	// The cover's faces go out again, without the account; no other's do.
	ps := takeMediaPubs(t, s)
	if len(ps) != 1 || ps[0].key != cover || ps[0].msg == nil || ps[0].msg.(*analysisv1.MediaFaces).GetAccountId() != "" {
		t.Errorf("published after the migration: %+v", ps)
	}

	// From a tks with the fix: no account when the maker isn't known.
	store(5, job(late, "tiktok", "tt:audio:8", "", "cover"))
	if _, err := s.ErasePersonal(ctx, accountErasure("r1", erSubject, erRep), ContractConsumer); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{cover, late} {
		if _, accounts := mediaRows(t, s, id); accounts["media_jobs"] != nil {
			t.Errorf("%s: account %v", id, accounts["media_jobs"])
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.media_jobs WHERE media_id = 'tt:media:avatar'`); n != 0 {
		t.Error("the erased account's profile picture stayed")
	}
}
