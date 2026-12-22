package store

import (
	"context"
	"testing"
	"time"

	mediav1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/media/v1"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// heldTables are where something of an analysed picture is kept, by media ID.
var heldTables = map[string]string{
	"media_jobs":        `SELECT count(*) FROM analysis.media_jobs WHERE media_id = $1`,
	"media_analyses":    `SELECT count(*) FROM analysis.media_analyses WHERE media_id = $1`,
	"face_media":        `SELECT count(*) FROM analysis.face_media WHERE media_id = $1`,
	"entity_mentions":   `SELECT count(*) FROM analysis.entity_mentions WHERE content_id = 'media:' || $1`,
	"analysis.media.v1": `SELECT count(*) FROM analysis.outbox WHERE topic = 'analysis.media.v1' AND key = $1`,
}

// withdrawSetup stores a sound's cover without an account, and a profile
// picture, a post's picture and another sound's cover, each analysed, with a
// logo and a face.
func withdrawSetup(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	for i, j := range []core.MediaJob{
		withdrawJob("cover", "tt:audio:1", "", "cover"),
		withdrawJob("avatar", erSubject, erSubject, "profile_picture"),
		withdrawJob("post", "tt:post:1", erSubject, "content"),
		withdrawJob("other", "tt:audio:2", "", "cover"),
	} {
		if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&j}, ContractConsumer); err != nil {
			t.Fatal(err)
		}
		finishWithdrawJob(t, s, j)
		storeJob(t, s, i+1, j)
	}
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.rollup_dirty`); err != nil {
		t.Fatal(err)
	}
}

func withdrawJob(id, owner, account, role string) core.MediaJob {
	return core.MediaJob{MediaID: "tt:media:" + id, OwnerContentID: owner, SourceID: account, Platform: "tiktok", Kind: "image", Role: role,
		Bucket: "b", Key: id, AckFormat: core.AckContract}
}

func finishWithdrawJob(t *testing.T, s *Store, j core.MediaJob) {
	t.Helper()
	if err := s.FinishMedia(context.Background(), MediaResult{Job: j, Consumer: ContractConsumer, OwnerTime: time.Now(),
		Result: core.MediaResult{Description: "وجه", Logos: []core.Logo{{ID: "asiacell", Name: "Asiacell", Confidence: 0.9}}},
		Prov:   core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
}

// held counts the tables that keep something of a picture.
func held(t *testing.T, s *Store, id string) (n int) {
	t.Helper()
	for name, q := range heldTables {
		if c := count(t, s, q, id); c > 1 {
			t.Fatalf("%s holds %s %d times", name, id, c)
		} else if c == 1 {
			n++
		}
	}
	return n
}

// TestWithdrawnSoundCover: in apply mode the cover of a sound its collector
// withdrew goes with all that was made of it, and stays away when it is
// announced again or its result arrives late. A withdrawn profile picture or
// post picture isn't touched (what an erasure does with them follows from
// the account), nor is another sound's cover.
func TestWithdrawnSoundCover(t *testing.T) {
	s := applyStore(t)
	ctx := context.Background()
	withdrawSetup(t, s)
	all := len(heldTables)
	for _, id := range []string{"tt:media:cover", "tt:media:avatar", "tt:media:post", "tt:media:other"} {
		if n := held(t, s, id); n != all {
			t.Fatalf("%s is in %d of %d places before", id, n, all)
		}
	}
	noted, erased, err := s.WithdrawMedia(ctx, []string{"tt:media:cover", "tt:media:cover", "tt:media:avatar", "tt:media:post", "tt:media:unknown"}, ContractConsumer)
	if err != nil || noted != 2 || erased != 1 {
		t.Fatalf("noted %d, erased %d, %v; want the cover and the unknown file noted, the cover erased", noted, erased, err)
	}
	if n := held(t, s, "tt:media:cover"); n != 0 {
		t.Errorf("the withdrawn cover is still in %d places", n)
	}
	for _, id := range []string{"tt:media:avatar", "tt:media:post", "tt:media:other"} {
		if n := held(t, s, id); n != all {
			t.Errorf("%s lost something: in %d of %d places", id, n, all)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_crop_deletes`); n != 1 {
		t.Errorf("%d crops to delete, want the cover's", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.rollup_dirty`); n != 1 {
		t.Errorf("%d days to work out again, want the cover's", n)
	}

	// Announced again, or for the first time after its withdrawal: it is
	// acknowledged, so its collector deletes the file, and not kept. Another
	// file under a withdrawn ID that isn't a sound's cover is kept.
	for _, c := range []struct {
		j    core.MediaJob
		want int
	}{
		{withdrawJob("cover", "tt:audio:1", "", "cover"), 0},
		{withdrawJob("unknown", "tt:audio:3", "", "cover"), 0},
		{withdrawJob("new", "tt:audio:4", "", "cover"), 1},
	} {
		if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.outbox`); err != nil {
			t.Fatal(err)
		}
		if n, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&c.j}, ContractConsumer); err != nil || n != c.want {
			t.Errorf("%s announced: %d kept, %v; want %d", c.j.MediaID, n, err, c.want)
		}
		if n := count(t, s, `SELECT count(*) FROM analysis.outbox WHERE topic = $1 AND key = $2`, topics.ContentMediaProcessed, c.j.MediaID); n != 1-c.want {
			t.Errorf("%s: %d acknowledgements, want %d", c.j.MediaID, n, 1-c.want)
		}
	}
	// A result and faces that were in flight.
	late := withdrawJob("cover", "tt:audio:1", "", "cover")
	finishWithdrawJob(t, s, late)
	storeJob(t, s, 9, late)
	if n := held(t, s, late.MediaID); n != 0 {
		t.Errorf("a late result was kept in %d places", n)
	}
	// The same record again changes nothing.
	if noted, erased, err := s.WithdrawMedia(ctx, []string{"tt:media:cover"}, ContractConsumer); err != nil || noted != 0 || erased != 0 {
		t.Errorf("again: %d %d %v", noted, erased, err)
	}
}

// TestWithdrawnPendingCover: a cover still waiting to be analysed is
// acknowledged as skipped, so that its collector deletes the file.
func TestWithdrawnPendingCover(t *testing.T) {
	s := applyStore(t)
	ctx := context.Background()
	j := withdrawJob("cover", "tt:audio:1", "", "cover")
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&j}, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	if _, erased, err := s.WithdrawMedia(ctx, []string{j.MediaID}, ContractConsumer); err != nil || erased != 1 {
		t.Fatalf("%d %v", erased, err)
	}
	var b []byte
	if err := s.DB.QueryRow(ctx, `SELECT payload FROM analysis.outbox WHERE topic = $1 AND key = $2`, topics.ContentMediaProcessed, j.MediaID).Scan(&b); err != nil {
		t.Fatal(err)
	}
	var m mediav1.MediaProcessed
	if err := proto.Unmarshal(b, &m); err != nil || m.GetStatus() != mediav1.ProcessStatus_PROCESS_STATUS_SKIPPED || m.GetReason() != "erased_subject" {
		t.Errorf("acknowledged as %v (%v)", &m, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.media_jobs`); n != 0 {
		t.Error("the job stayed")
	}
}

// TestWithdrawnMediaModes: record mode notes the ID and changes nothing, not
// even a cover announced later; apply mode without the hash key is the same;
// once apply mode has its key, what waited is erased. Off mode keeps nothing.
func TestWithdrawnMediaModes(t *testing.T) {
	s := applyStore(t)
	ctx := context.Background()
	key := s.ErasureKey
	withdrawSetup(t, s)
	all := len(heldTables)
	ids := []string{"tt:media:cover", "tt:media:later"}

	s.ErasureMode = config.ErasureOff
	if noted, erased, err := s.WithdrawMedia(ctx, ids, ContractConsumer); err != nil || noted+erased != 0 ||
		count(t, s, `SELECT count(*) FROM analysis.withdrawn_media`) != 0 {
		t.Fatalf("off: %d %d %v", noted, erased, err)
	}
	s.ErasureMode = config.ErasureRecord
	if noted, erased, err := s.WithdrawMedia(ctx, ids, ContractConsumer); err != nil || noted != 2 || erased != 0 {
		t.Fatalf("record: %d %d %v", noted, erased, err)
	}
	later := withdrawJob("later", "tt:audio:3", "", "cover")
	if n, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&later}, ContractConsumer); err != nil || n != 1 {
		t.Fatalf("record mode refused a cover: %d %v", n, err)
	}
	for _, mode := range []string{config.ErasureRecord, config.ErasureApply} {
		s.ErasureMode, s.ErasureKey = mode, nil
		if n, err := s.ApplyWithdrawnMedia(ctx, ContractConsumer); err != nil || n != 0 {
			t.Fatalf("%s without a key: %d %v", mode, n, err)
		}
	}
	if n := held(t, s, "tt:media:cover"); n != all {
		t.Fatalf("erased before apply mode had its key: in %d of %d places", n, all)
	}
	s.ErasureKey = key
	if n, err := s.ApplyWithdrawnMedia(ctx, ContractConsumer); err != nil || n != 2 {
		t.Fatalf("apply: %d %v", n, err)
	}
	if held(t, s, "tt:media:cover") != 0 || held(t, s, "tt:media:later") != 0 {
		t.Error("a cover that waited stayed")
	}
	// Back in record mode, what apply mode erased stays away.
	s.ErasureMode = config.ErasureRecord
	if n, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&later}, ContractConsumer); err != nil || n != 0 {
		t.Errorf("an erased cover came back: %d %v", n, err)
	}
}
