package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	mediav1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/media/v1"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// bucket is a stand-in faces bucket.
type bucket struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (b *bucket) Put(_ context.Context, key string, jpeg []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objs[key] = jpeg
	return nil
}

func (b *bucket) Delete(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objs, key)
	return nil
}

func (b *bucket) has(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.objs[key]
	return ok
}

// TestFacesEndToEnd: with faces on (a stand-in face server over HTTP, a
// stand-in bucket), the media role sends a post's image to the server with
// the settings, keeps the face found with its crop and links the media;
// then the image is analysed as before. The matcher puts the face in a new
// unknown group, and the media item and the group come off Kafka (F4,
// analysis.media_faces.v1 and analysis.face_groups.v1) with the contract's
// headers, passing its checks in production mode. Then our admin defines
// the group as a person in the staff console (portal.face_actions.v1, F5):
// the person, with the portal's reference, comes off
// analysis.persons.v1; an action on a group that isn't there is refused
// and kept; a record that fails the contract is passed over.
func TestFacesEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	e := newE2E(t, ctx, []string{"content"})
	a := e.app
	if err := a.Store.EnsureFaces(ctx); errors.Is(err, store.ErrNoVector) {
		t.Skipf("no pgvector in the test database: %v", err)
	}
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/faces" || r.URL.Query().Get("min_face_px") != "40" {
			http.Error(w, "unexpected request "+r.URL.String(), http.StatusBadRequest)
			return
		}
		if b, _ := io.ReadAll(r.Body); len(b) == 0 {
			http.Error(w, "no image", http.StatusBadRequest)
			return
		}
		requests.Add(1)
		v := make([]float32, faces.Dims)
		v[3] = 1
		res := faces.Result{Detector: faces.Detector, Embedder: faces.Embedder, Width: 64, Height: 48, Found: 1,
			Faces: []faces.Face{{Box: [4]float32{8, 4, 30, 36}, Score: 0.95, Sharpness: 300, Vector: v, Crop: []byte{0xFF, 0xD8, 0xFF, 0xE0}}}}
		_ = json.NewEncoder(w).Encode(res)
	}))
	defer srv.Close()
	e.cfg.Analysis.Faces.Enabled, e.cfg.Analysis.Faces.URL = true, srv.URL
	e.cfg.Analysis.Faces.Match.Every = 200 * time.Millisecond
	// A round put back and the next one asked for: with nothing stored
	// before, both end at once and the matcher goes on.
	e.cfg.Analysis.Faces.Match.RegroupBack, e.cfg.Analysis.Faces.Match.Regroup = 1, 2
	// The same for the clean-up of the named people's groups.
	e.cfg.Analysis.Faces.Match.CleanCheck, e.cfg.Analysis.Faces.Match.CleanBack, e.cfg.Analysis.Faces.Match.Clean = true, 1, 2
	e.cfg.Analysis.Faces.Actions.Enabled = true
	e.cfg.Analysis.Faces.Actions.ConsumerGroup = fmt.Sprintf("analysis-face-actions-%d", rand.Int64N(1<<30))
	crops := &bucket{objs: map[string][]byte{}}
	a.Crops = crops
	img := pngFile(t)
	a.Objects = files{"media/fb/1.png": img}
	sha := "f1" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"

	pf := fakePlatform{t: t, prod: e.prod}
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	pf.send(ctx, topics.ContentPost, "fb:post:1", &contentv1.Post{Envelope: envelope("post", "fb:post:1", "1", now, now.UnixMicro()),
		AccountId: "fb:account:9", Text: &contentv1.Text{Text: "صورة", PlatformLanguage: "ar"},
		Status: &contentv1.Status{Availability: contentv1.Availability_AVAILABILITY_VISIBLE}, PublishedAt: published(now)})
	pf.send(ctx, topics.ContentMediaReady, "fb:media:1", &mediav1.MediaReady{EventId: "evt-media-1", Platform: "fb", MediaId: "fb:media:1",
		OwnerId: "fb:post:1", OwnerKind: "post", AccountId: "fb:account:9", Type: contentv1.MediaType_MEDIA_TYPE_IMAGE,
		Role:     contentv1.MediaRole_MEDIA_ROLE_CONTENT,
		Object:   &mediav1.StorageObject{Bucket: "media", Key: "fb/1.png", SizeBytes: int64(len(img)), Sha256: sha},
		StoredAt: timestamppb.New(now), DeleteAfter: timestamppb.New(now.Add(72 * time.Hour)),
		RequiredConsumers: []string{store.ContractConsumer}, Attempt: 1})

	stop := e.run(t, ctx, "ingest", "pipeline", "media", "relay")
	defer stop()
	waitFor(t, ctx, func() bool {
		return count(t, a, `SELECT count(*) FROM analysis.media_jobs WHERE media_id = 'fb:media:1' AND state = 'done'`) == 1
	})
	if requests.Load() != 1 {
		t.Fatalf("face server asked %d times, want once", requests.Load())
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.faces f JOIN analysis.face_media m USING (sha256)
		WHERE m.media_id = 'fb:media:1' AND m.owner_content_id = 'fb:post:1' AND m.owner_kind = 'post'
		  AND f.sha256 = '`+sha+`' AND f.crop_key = '`+sha+`/0.jpg'`); n != 1 {
		t.Fatalf("faces kept and linked: %d, want 1", n)
	}
	// The owner kind as announced, carried through the media queue.
	if n := count(t, a, `SELECT count(*) FROM analysis.media_jobs WHERE media_id = 'fb:media:1' AND owner_kind = 'post'`); n != 1 {
		t.Fatal("the announced owner kind isn't kept with the media job")
	}
	if !crops.has(sha + "/0.jpg") {
		t.Fatal("crop not in the bucket")
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.media_analyses WHERE media_id = 'fb:media:1'`); n != 1 {
		t.Fatal("image not analysed after its faces")
	}

	prefix, prod := e.cfg.Kafka.TopicPrefix, conformance.Options{Production: true}
	var mf analysisv1.MediaFaces
	decode(t, consume(t, ctx, e.brokers, prefix+topics.AnalysisMediaFaces, 1)["fb:media:1"], &mf)
	if err := conformance.MediaFaces(&mf, prod); err != nil {
		t.Errorf("media_faces: %v", err)
	}
	if len(mf.GetFaces()) != 1 {
		t.Fatalf("media_faces: %v, want the face found", &mf)
	}
	f := mf.GetFaces()[0]
	if f.GetMatch() != analysisv1.FaceMatch_FACE_MATCH_UNKNOWN || f.GetCropKey() != sha+"/0.jpg" || mf.GetAccountId() != "fb:account:9" ||
		f.GetLeft() != 0.125 || f.GetWidth() != 30.0/64 {
		t.Errorf("media_faces: %v", &mf)
	}
	var g analysisv1.FaceGroup
	decode(t, consume(t, ctx, e.brokers, prefix+topics.AnalysisFaceGroups, 1)[f.GetGroupId()], &g)
	if err := conformance.FaceGroup(&g, prod); err != nil || g.GetFaces() != 1 || g.GetMedia() != 1 || g.GetCoverFaceId() != f.GetFaceId() {
		t.Errorf("face group %v: %v", &g, err)
	}

	// The staff console defines the group as a person.
	at := timestamppb.New(time.Now().Add(-time.Minute))
	ref := uuid.NewString()
	action := func(t portalv1.FaceActionType, edit func(*portalv1.FaceAction)) *portalv1.FaceAction {
		m := &portalv1.FaceAction{EventId: uuid.NewString(), ActionId: uuid.NewString(), Action: t, OccurredAt: at, ActorUserId: "u1",
			ActorRole: portalv1.ActorRole_ACTOR_ROLE_STAFF_ADMIN, ActorEntityId: conformance.StaffEntity, Surface: "staff_console",
			ClientBuild: "e2e"}
		edit(m)
		return m
	}
	define := action(portalv1.FaceActionType_FACE_ACTION_TYPE_DEFINE, func(m *portalv1.FaceAction) {
		m.GroupIds, m.PersonRef, m.DisplayName = []string{f.GetGroupId()}, ref, "Person One"
	})
	missing := action(portalv1.FaceActionType_FACE_ACTION_TYPE_MERGE_GROUPS, func(m *portalv1.FaceAction) {
		m.GroupIds, m.TargetGroupId = []string{"fg:987654321"}, f.GetGroupId()
	})
	bad := action(portalv1.FaceActionType_FACE_ACTION_TYPE_UNDO, func(m *portalv1.FaceAction) { m.UndoneActionId = "not-a-uuid" })
	for _, m := range []*portalv1.FaceAction{define, missing, bad} {
		pf.send(ctx, topics.PortalFaceActions, m.GetActionId(), m)
	}
	waitFor(t, ctx, func() bool {
		return count(t, a, `SELECT count(*) FROM analysis.face_actions WHERE action_id = '`+define.GetActionId()+`'`) == 1 &&
			count(t, a, `SELECT count(*) FROM analysis.face_action_refusals`) == 1
	})
	if n := count(t, a, `SELECT count(*) FROM analysis.face_action_refusals WHERE action_id = '`+missing.GetActionId()+`'
		AND reason = 'refused' AND action = 'merge_groups' AND actor_role = 'staff_admin'`); n != 1 {
		t.Fatal("the merge of a missing group isn't kept as refused")
	}
	var person string
	for _, r := range consume(t, ctx, e.brokers, prefix+topics.AnalysisPersons, 1) {
		var p analysisv1.Person
		decode(t, r, &p)
		if err := conformance.Person(&p, prod); err != nil || p.GetName() != "Person One" || p.GetPersonRef() != ref {
			t.Fatalf("person %v: %v", &p, err)
		}
		person = p.GetPersonId()
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.persons WHERE 'person:' || person_id = '`+person+`' AND person_ref = '`+ref+`'`); n != 1 {
		t.Fatalf("the person %q doesn't keep the portal's reference", person)
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.face_cleanup_rounds WHERE round = 1 AND back_at IS NOT NULL OR round = 2 AND back_at IS NULL`); n != 2 {
		t.Fatalf("%d of the 2 clean-up steps asked for ended", n)
	}
}
