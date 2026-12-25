package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestErasePersonalFBFiles: fbs files what it announces itself under
// "fb:page:<n>", an erasure names the account "fb:account:<n>". The erased
// account's own picture goes with its analysis and mentions, its post's photo
// stays under the replacement, another account's files stay as they are, and
// a file that comes later is treated the same way.
func TestErasePersonalFBFiles(t *testing.T) {
	s := testStore(t)
	testenv.VersionsFromOne(t, s.DB)
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	s.ErasureMode = config.ErasureApply
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour)
	const subj, rep = "fb:account:9", "fb:account:erased:r1"
	file := func(id, owner, source, role string) core.MediaJob {
		return core.MediaJob{MediaID: id, OwnerContentID: owner, Platform: "facebook", SourceID: source, Kind: "photo", Role: role,
			Bucket: "b", Key: id, AckFormat: "fb"}
	}
	pic := file("u-pic", "fb:page:9", "fb:page:9", "profile_picture")
	photo := file("u-photo", "fb:post:3", "fb:page:9", "")
	other := file("u-other", "fb:post:4", "fb:page:8", "")
	waiting := file("u-wait", "fb:page:9", "fb:page:9", "profile_picture")
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&pic, &photo, &other, &waiting}, "analysis"); err != nil {
		t.Fatal(err)
	}
	for _, j := range []core.MediaJob{pic, photo, other} {
		if err := s.FinishMedia(ctx, MediaResult{Job: j, OwnerTime: at, Consumer: "analysis",
			Result: core.MediaResult{Description: "صورة", Logos: []core.Logo{{ID: "asiacell", Name: "Asiacell", Confidence: 0.9}}},
			Prov:   core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ErasePersonal(ctx, core.PersonalErasure{EventID: "ev1", RequestID: "req1", Subject: core.ErasureAccount, Platform: "fb",
		SubjectID: subj, ReplacementID: rep, OrderRef: "D-098/1"}, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM analysis.media_analyses WHERE media_id = 'u-pic'`:                                          0,
		`SELECT count(*) FROM analysis.entity_mentions WHERE content_id = 'media:u-pic'`:                                 0,
		`SELECT count(*) FROM analysis.media_analyses WHERE media_id = 'u-photo' AND source_id = '` + rep + `'`:          1,
		`SELECT count(*) FROM analysis.entity_mentions WHERE content_id = 'media:u-photo' AND source_id = '` + rep + `'`: 1,
		`SELECT count(*) FROM analysis.media_analyses WHERE media_id = 'u-other' AND source_id = 'fb:page:8'`:            1,
		`SELECT count(*) FROM analysis.media_jobs WHERE state = 'pending'`:                                               0,
		`SELECT count(*) FROM analysis.media_jobs WHERE source_id IN ('fb:page:9', '` + subj + `')`:                      0,
		`SELECT count(*) FROM analysis.media_jobs WHERE owner_content_id IN ('fb:page:9', '` + subj + `')`:               0,
		`SELECT count(*) FROM analysis.media_analyses WHERE source_id IN ('fb:page:9', '` + subj + `')`:                  0,
		`SELECT count(*) FROM analysis.entity_mentions WHERE source_id IN ('fb:page:9', '` + subj + `')`:                 0,
	} {
		if n := count(t, s, q); n != want {
			t.Errorf("%s: %d, want %d", q, n, want)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.rollup_dirty`); n == 0 {
		t.Error("no rollup day marked")
	}
	// Announced after the erasure.
	pic2 := file("u-pic2", "fb:page:9", "fb:page:9", "profile_picture")
	photo2 := file("u-photo2", "fb:post:5", "fb:page:9", "")
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&pic2, &photo2}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.media_jobs WHERE media_id = 'u-pic2'`); n != 0 {
		t.Error("a later picture of the erased account was kept")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.media_jobs WHERE media_id = 'u-photo2' AND source_id = $1`, rep); n != 1 {
		t.Error("a later photo isn't under the replacement")
	}
}
