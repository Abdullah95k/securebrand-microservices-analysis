package store

import (
	"context"
	"fmt"
	"math"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// facePub is one face record taken from the outbox.
type facePub struct {
	topic, key string
	msg        proto.Message // nil: a tombstone
}

// takeFacePubs runs the publish job and takes the person, group and
// proposal records it wrote from the outbox, each checked against the
// contract (production mode).
func takeFacePubs(t *testing.T, s *Store) []facePub {
	t.Helper()
	return takePubs(t, s, topics.AnalysisPersons, topics.AnalysisFaceGroups, topics.AnalysisFaceProposals)
}

// takeMediaPubs is takeFacePubs for analysis.media_faces.v1.
func takeMediaPubs(t *testing.T, s *Store) []facePub {
	t.Helper()
	return takePubs(t, s, topics.AnalysisMediaFaces)
}

func takePubs(t *testing.T, s *Store, ts ...string) []facePub {
	t.Helper()
	ctx := context.Background()
	if _, err := s.PublishFaces(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB.Query(ctx, `DELETE FROM analysis.outbox WHERE topic = ANY($1) RETURNING id, topic, key, payload`, ts)
	if err != nil {
		t.Fatal(err)
	}
	type rec struct {
		id         int64
		topic, key string
		payload    []byte
	}
	var recs []rec
	for rows.Next() {
		var r rec
		if err := rows.Scan(&r.id, &r.topic, &r.key, &r.payload); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, r)
	}
	rows.Close()
	sort.Slice(recs, func(i, j int) bool { return recs[i].id < recs[j].id })
	opt := conformance.Options{Production: true}
	var out []facePub
	for _, r := range recs {
		p := facePub{topic: r.topic, key: r.key}
		if r.payload != nil {
			var cerr error
			switch r.topic {
			case topics.AnalysisPersons:
				m := &analysisv1.Person{}
				mustUnmarshal(t, r.payload, m)
				p.msg, cerr = m, conformance.Person(m, opt)
				if m.GetPersonId() != r.key {
					t.Fatalf("person key %q, record %q", r.key, m.GetPersonId())
				}
			case topics.AnalysisFaceGroups:
				m := &analysisv1.FaceGroup{}
				mustUnmarshal(t, r.payload, m)
				p.msg, cerr = m, conformance.FaceGroup(m, opt)
				if m.GetGroupId() != r.key {
					t.Fatalf("group key %q, record %q", r.key, m.GetGroupId())
				}
			case topics.AnalysisFaceProposals:
				m := &analysisv1.FaceProposal{}
				mustUnmarshal(t, r.payload, m)
				p.msg, cerr = m, conformance.FaceProposal(m, opt)
				if m.GetProposalId() != r.key {
					t.Fatalf("proposal key %q, record %q", r.key, m.GetProposalId())
				}
			case topics.AnalysisMediaFaces:
				m := &analysisv1.MediaFaces{}
				mustUnmarshal(t, r.payload, m)
				p.msg, cerr = m, conformance.MediaFaces(m, opt)
				if m.GetMediaId() != r.key {
					t.Fatalf("media key %q, record %q", r.key, m.GetMediaId())
				}
			}
			if cerr != nil {
				t.Fatalf("%s %s fails the contract: %v (%v)", r.topic, r.key, cerr, p.msg)
			}
		}
		out = append(out, p)
	}
	return out
}

func mustUnmarshal(t *testing.T, b []byte, m proto.Message) {
	t.Helper()
	if err := proto.Unmarshal(b, m); err != nil {
		t.Fatal(err)
	}
}

// lastPub is the last record for a key (nil if none; a tombstone is a
// facePub with no msg).
func lastPub(ps []facePub, topic, key string) *facePub {
	var last *facePub
	for i := range ps {
		if ps[i].topic == topic && ps[i].key == key {
			last = &ps[i]
		}
	}
	return last
}

// contractMedia marks a stored file's media as announced through the
// contract, so its faces go on analysis.media_faces.v1.
func contractMedia(t *testing.T, s *Store, sha string) {
	t.Helper()
	if _, err := s.DB.Exec(context.Background(), `INSERT INTO analysis.media_jobs (media_id, owner_content_id, platform, source_id, kind,
			bucket, key, ack_format, state)
		SELECT media_id, owner_content_id, platform, source_id, kind, 'b', media_id, 'contract', 'done' FROM analysis.face_media WHERE sha256 = $1`, sha); err != nil {
		t.Fatal(err)
	}
}

// TestPublishFaces (F4, contracts v1.9.0): the groups, known people and
// proposals go out as they change, each at its next version, only when
// it changed, and every record passes the contract's checks. A group's
// media and cover count only media published through the contract; a
// person an entity's user defined names that entity until our team
// confirms the link; a proposal about a face readers can't look at waits
// until its file is announced through the contract; an erased person gets
// a tombstone.
func TestPublishFaces(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	a1 := storeAt(t, s, "fb:page:1", 1)
	a2 := storeAt(t, s, "fb:page:1", 1)
	b1 := storeAt(t, s, "fb:page:1", 2)
	contractMedia(t, s, a2)
	contractMedia(t, s, b1)
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	gA, _, _ := groupOf(t, s, a1, 0)
	gB, _, _ := groupOf(t, s, b1, 0)
	keyA, keyB := fmt.Sprintf("fg:%d", gA), fmt.Sprintf("fg:%d", gB)

	ps := takeFacePubs(t, s)
	ga := lastPub(ps, topics.AnalysisFaceGroups, keyA)
	if ga == nil || lastPub(ps, topics.AnalysisFaceGroups, keyB) == nil {
		t.Fatalf("no records for the new groups: %+v", ps)
	}
	g := ga.msg.(*analysisv1.FaceGroup)
	if g.GetState() != analysisv1.FaceGroupState_FACE_GROUP_STATE_OPEN || g.GetFaces() != 2 || g.GetMedia() != 1 ||
		g.GetCoverFaceId() != fmt.Sprintf("face:%d", faceID(t, s, a2)) || g.GetPersonId() != "" {
		t.Fatalf("group A: %v (want open, 2 faces, 1 published media, a2's face as cover)", g)
	}
	firstVersion := g.GetVersion()
	if g.GetEventId() != fmt.Sprintf("%s:%d", keyA, firstVersion) {
		t.Fatalf("event_id %q", g.GetEventId())
	}
	if again := takeFacePubs(t, s); len(again) != 0 {
		t.Fatalf("a second round with nothing changed sent %d records", len(again))
	}

	// Our team defines A: the person, and A linked and confirmed.
	p1 := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: gA, Name: "Person One"}).Person
	ps = takeFacePubs(t, s)
	pr := lastPub(ps, topics.AnalysisPersons, fmt.Sprintf("person:%d", p1))
	if pr == nil {
		t.Fatalf("no person record: %+v", ps)
	}
	if p := pr.msg.(*analysisv1.Person); p.GetName() != "Person One" || p.GetGroups() != 1 || p.GetReferenceFaces() != 2 || p.GetDefinedByEntityId() != "" {
		t.Fatalf("person: %v", p)
	}
	g = lastPub(ps, topics.AnalysisFaceGroups, keyA).msg.(*analysisv1.FaceGroup)
	if g.GetState() != analysisv1.FaceGroupState_FACE_GROUP_STATE_LINKED || g.GetPersonId() != fmt.Sprintf("person:%d", p1) ||
		g.GetLinkReview() != analysisv1.LinkReview_LINK_REVIEW_CONFIRMED || g.GetVersion() != firstVersion+1 {
		t.Fatalf("group A after define: %v", g)
	}

	// An entity's user defines B: the person names the entity, the link is
	// pending, and a confirm_link proposal goes out with the entity.
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ('acme', 'Acme')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.client_sources (client_id, source_id) VALUES ('acme', 'fb:page:1')`); err != nil {
		t.Fatal(err)
	}
	acme := FaceActor{ID: "u1", Role: FaceRoleEntity, Entity: "acme"}
	p2 := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: gB, Name: "Person Two", Actor: acme}).Person
	confirm := openProposal(t, s, faceConfirmLink, 0, gB, p2)
	ps = takeFacePubs(t, s)
	if p := lastPub(ps, topics.AnalysisPersons, fmt.Sprintf("person:%d", p2)).msg.(*analysisv1.Person); p.GetDefinedByEntityId() != "acme" {
		t.Fatalf("person two: %v, want defined by acme", p)
	}
	g = lastPub(ps, topics.AnalysisFaceGroups, keyB).msg.(*analysisv1.FaceGroup)
	if g.GetLinkReview() != analysisv1.LinkReview_LINK_REVIEW_PENDING || g.GetLinkEntityId() != "acme" {
		t.Fatalf("group B: %v, want pending by acme", g)
	}
	keyC := fmt.Sprintf("prop:%d", confirm)
	c := lastPub(ps, topics.AnalysisFaceProposals, keyC)
	if c == nil {
		t.Fatalf("no confirm_link record: %+v", ps)
	}
	if m := c.msg.(*analysisv1.FaceProposal); m.GetKind() != analysisv1.FaceProposalKind_FACE_PROPOSAL_KIND_CONFIRM_LINK ||
		m.GetState() != analysisv1.FaceProposalState_FACE_PROPOSAL_STATE_OPEN || m.GetLinkEntityId() != "acme" || m.GetGroupId() != keyB {
		t.Fatalf("confirm_link: %v", m)
	}

	// Our team accepts it from the portal (a UUID): the link is confirmed,
	// the person no longer names acme, and the proposal says who decided.
	action := uuid.NewString()
	mustAct(t, s, FaceAction{ID: action, Kind: FaceActAccept, Proposal: confirm})
	ps = takeFacePubs(t, s)
	if p := lastPub(ps, topics.AnalysisPersons, fmt.Sprintf("person:%d", p2)).msg.(*analysisv1.Person); p.GetDefinedByEntityId() != "" {
		t.Fatalf("person two after our team confirmed: %v", p)
	}
	if g := lastPub(ps, topics.AnalysisFaceGroups, keyB).msg.(*analysisv1.FaceGroup); g.GetLinkReview() != analysisv1.LinkReview_LINK_REVIEW_CONFIRMED {
		t.Fatalf("group B after confirming: %v", g)
	}
	if m := lastPub(ps, topics.AnalysisFaceProposals, keyC).msg.(*analysisv1.FaceProposal); m.GetState() != analysisv1.FaceProposalState_FACE_PROPOSAL_STATE_ACCEPTED ||
		m.GetDecidedAt() == nil || m.GetDecidedByActionId() != action || m.GetLinkEntityId() != "acme" {
		t.Fatalf("confirm_link after accepting: %v", m)
	}

	// A new face of person two in fbs's own media joins group B as a
	// possible match: the proposal waits off the topic (readers couldn't
	// look at the face) until the file is announced through the contract.
	late := storeAt(t, s, "fb:page:1", 2)
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	lateProp := openProposal(t, s, "possible_match", faceID(t, s, late), 0, p2)
	if lateProp == 0 {
		t.Fatal("no possible match for the new face")
	}
	keyL := fmt.Sprintf("prop:%d", lateProp)
	ps = takeFacePubs(t, s)
	if pub := lastPub(ps, topics.AnalysisFaceProposals, keyL); pub != nil {
		t.Fatalf("a proposal about a face only in fbs's media went out: %v", pub.msg)
	}
	if g := lastPub(ps, topics.AnalysisFaceGroups, keyB).msg.(*analysisv1.FaceGroup); g.GetFaces() != 2 || g.GetMedia() != 1 {
		t.Fatalf("group B with the new face: %v, want 2 faces in 1 published media", g)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.media_jobs (media_id, platform, source_id, kind, bucket, key, ack_format, state)
		VALUES ('c-late', 'facebook', 'fb:page:1', 'photo', 'b', 'c-late', 'contract', 'done')`); err != nil {
		t.Fatal(err)
	}
	if err := s.LinkFaceMedia(ctx, late, faceJob("c-late", "fb:post:y", "fb:page:1")); err != nil {
		t.Fatal(err)
	}
	ps = takeFacePubs(t, s)
	if pub := lastPub(ps, topics.AnalysisFaceProposals, keyL); pub == nil ||
		pub.msg.(*analysisv1.FaceProposal).GetState() != analysisv1.FaceProposalState_FACE_PROPOSAL_STATE_OPEN {
		t.Fatalf("the possible match after its file was announced: %+v", pub)
	}
	if g := lastPub(ps, topics.AnalysisFaceGroups, keyB).msg.(*analysisv1.FaceGroup); g.GetMedia() != 2 {
		t.Fatalf("group B after the file was announced: %v, want 2 published media", g)
	}

	// A seed from a fbs page goes out in the contract's account form.
	testFileN++
	pic := fmt.Sprintf("%064x", testFileN)
	if _, err := s.StoreFaces(ctx, FaceFile{SHA256: pic, Status: FacesChecked, Detector: "yunet-2023mar", Embedder: "sface-2021dec",
		Width: 100, Height: 100, Frames: 1, Found: 1, Kept: 1}, []StoredFace{{Box: [4]float32{1, 2, 3, 4}, Score: 0.9, Sharpness: 100,
		Quality: 0.7, Embedder: "sface-2021dec", Vector: personFace(7, 1), CropKey: pic + "/0.jpg"}}, faceJob("pp7", "fb:page:7", "fb:page:7")); err != nil {
		t.Fatal(err)
	}
	contractMedia(t, s, pic)
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.client_sources (client_id, source_id) VALUES ('acme', 'fb:page:7')`); err != nil {
		t.Fatal(err)
	}
	p3 := mustAct(t, s, FaceAction{Kind: FaceActSeed, Account: "fb:page:7", Name: "Page Owner"}).Person
	seed := openProposal(t, s, "seed", faceID(t, s, pic), 0, p3)
	ps = takeFacePubs(t, s)
	if m := lastPub(ps, topics.AnalysisFaceProposals, fmt.Sprintf("prop:%d", seed)); m == nil ||
		m.msg.(*analysisv1.FaceProposal).GetAccountId() != "fb:account:7" {
		t.Fatalf("seed proposal: %+v", m)
	}

	// Erasing person one: a tombstone; their groups go out without them.
	mustAct(t, s, FaceAction{Kind: FaceActErasePerson, Person: p1})
	ps = takeFacePubs(t, s)
	if tb := lastPub(ps, topics.AnalysisPersons, fmt.Sprintf("person:%d", p1)); tb == nil || tb.msg != nil {
		t.Fatalf("erased person: %+v, want a tombstone", tb)
	}
	if again := takeFacePubs(t, s); len(again) != 0 {
		t.Fatalf("after the erasure, a second round sent %d records", len(again))
	}
}

// TestFaceTombstonesTwice: a tombstone goes out again once
// tombstoneAgain has passed, and only once more, so Kafka closes the file
// that holds the record before it; not for a key that has a record again.
func TestFaceTombstonesTwice(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	later := func() { // tombstoneAgain passes
		t.Helper()
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.face_published SET again_at = again_at - $1::interval`, tombstoneAgain+time.Second); err != nil {
			t.Fatal(err)
		}
	}
	p := mustAct(t, s, FaceAction{Kind: FaceActPersonAdd, Name: "Person One"}).Person
	key := fmt.Sprintf("person:%d", p)
	if m := lastPub(takeFacePubs(t, s), topics.AnalysisPersons, key); m == nil || m.msg == nil {
		t.Fatalf("a new person: %+v", m)
	}
	mustAct(t, s, FaceAction{Kind: FaceActErasePerson, Person: p})
	if m := lastPub(takeFacePubs(t, s), topics.AnalysisPersons, key); m == nil || m.msg != nil {
		t.Fatalf("erased: %+v, want a tombstone", m)
	}
	if ps := takeFacePubs(t, s); len(ps) != 0 {
		t.Fatalf("sent again at once: %+v", ps)
	}
	later()
	if ps := takeFacePubs(t, s); len(ps) != 1 || ps[0].key != key || ps[0].topic != topics.AnalysisPersons || ps[0].msg != nil {
		t.Fatalf("the second time: %+v, want one tombstone", ps)
	}
	later()
	if ps := takeFacePubs(t, s); len(ps) != 0 {
		t.Fatalf("a third time: %+v", ps)
	}

	// A media item gone, then back before the second tombstone is due: its
	// new record stays.
	contractFile(t, s, "fb:media:1", "image", FaceFile{Width: 100, Height: 100, Frames: 1})
	if m := lastPub(takeMediaPubs(t, s), topics.AnalysisMediaFaces, "fb:media:1"); m == nil || m.msg == nil {
		t.Fatalf("a media item: %+v", m)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET ack_format = 'none' WHERE media_id = 'fb:media:1'`); err != nil {
		t.Fatal(err)
	}
	if m := lastPub(takeMediaPubs(t, s), topics.AnalysisMediaFaces, "fb:media:1"); m == nil || m.msg != nil {
		t.Fatalf("the media item gone: %+v, want a tombstone", m)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET ack_format = $1 WHERE media_id = 'fb:media:1'`, core.AckContract); err != nil {
		t.Fatal(err)
	}
	if m := lastPub(takeMediaPubs(t, s), topics.AnalysisMediaFaces, "fb:media:1"); m == nil || m.msg == nil {
		t.Fatalf("the media item back: %+v", m)
	}
	later()
	if ps := takeMediaPubs(t, s); len(ps) != 0 {
		t.Fatalf("a record is out there, and a tombstone followed: %+v", ps)
	}
}

// TestFaceVersionsAfterRestore: a record's version is at least the time in
// minutes, so what goes out after a restore from a backup beats what was
// sent before it, both for a key the backup had, at an older version, and
// for one it didn't have.
func TestFaceVersionsAfterRestore(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	p := mustAct(t, s, FaceAction{Kind: FaceActPersonAdd, Name: "Person One"}).Person
	key := fmt.Sprintf("person:%d", p)
	version := func(what string) int {
		t.Helper()
		m := lastPub(takeFacePubs(t, s), topics.AnalysisPersons, key)
		if m == nil || m.msg == nil {
			t.Fatalf("%s: no record", what)
		}
		return int(m.msg.(*analysisv1.Person).GetVersion())
	}
	minutes := int(time.Now().Unix() / 60)
	if v := version("new"); v < minutes || v > minutes+1 {
		t.Fatalf("first version %d, want the time in minutes (%d)", v, minutes)
	}
	for what, q := range map[string]string{
		"the backup's older version": `UPDATE analysis.face_published SET version = 3 WHERE topic = 'person' AND key = $1`,
		"not in the backup":          `DELETE FROM analysis.face_published WHERE topic = 'person' AND key = $1`,
	} {
		if _, err := s.DB.Exec(ctx, q, fmt.Sprint(p)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.persons SET name = name || '.' WHERE person_id = $1`, p); err != nil {
			t.Fatal(err)
		}
		if v := version(what); v < minutes {
			t.Fatalf("%s: version %d, want at least %d", what, v, minutes)
		}
	}
}

// contractFile stores a file's faces under a media item announced through
// the contract (its job first, as when content.media.ready.v1 is read),
// of post fb:post:1 in account fb:account:9.
func contractFile(t *testing.T, s *Store, media, kind string, f FaceFile, faces ...StoredFace) string {
	t.Helper()
	ctx := context.Background()
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.media_jobs (media_id, owner_content_id, platform, source_id, kind, role,
			bucket, key, ack_format, state)
		VALUES ($1, 'fb:post:1', 'facebook', 'fb:account:9', $2, 'content', 'media', $1, $3, 'done')`, media, kind, core.AckContract); err != nil {
		t.Fatal(err)
	}
	testFileN++
	sha := fmt.Sprintf("%064x", testFileN)
	f.SHA256, f.Status, f.Detector, f.Embedder, f.Kept = sha, FacesChecked, "yunet-2023mar", "sface-2021dec", len(faces)
	for j := range faces {
		x := &faces[j]
		x.Index, x.Score, x.Sharpness, x.Quality, x.Embedder = j, 0.9, 100, 0.7, "sface-2021dec"
		x.CropKey = fmt.Sprintf("%s/%d.jpg", sha, j)
	}
	job := core.MediaJob{MediaID: media, OwnerContentID: "fb:post:1", Platform: "facebook", SourceID: "fb:account:9", Kind: kind}
	if _, err := s.StoreFaces(ctx, f, faces, job); err != nil {
		t.Fatal(err)
	}
	return sha
}

func near(a, b float32) bool { return math.Abs(float64(a-b)) < 1e-5 }

// TestPublishMediaFaces (F4 part 2, contracts v1.9.0): a media item
// announced through the contract goes on analysis.media_faces.v1 once all
// its file's faces are matched (at once if it has none), and again, at its
// next version, when a face is matched, moved, marked not a face or linked,
// or its job's details change; its job gone (an erased account's
// pictures), a tombstone. A video's face carries its frame; fbs's own
// media have no record. Every record passes the contract's checks.
func TestPublishMediaFaces(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	const key = "fb:media:1"
	img := contractFile(t, s, key, "image", FaceFile{Width: 200, Height: 100, Frames: 1, Found: 3, Small: 1},
		StoredFace{Box: [4]float32{20, 10, 40, 50}, Vector: personFace(11, 1)},
		StoredFace{Box: [4]float32{180, 60, 40, 50}, Vector: personFace(12, 1)})
	// A checked file without faces needs no matching.
	contractFile(t, s, "fb:media:3", "image", FaceFile{Width: 100, Height: 100, Frames: 1})
	ps := takeMediaPubs(t, s)
	if p := lastPub(ps, topics.AnalysisMediaFaces, key); p != nil {
		t.Fatalf("a media item went out before its faces were matched: %v", p.msg)
	}
	if p := lastPub(ps, topics.AnalysisMediaFaces, "fb:media:3"); p == nil || len(p.msg.(*analysisv1.MediaFaces).GetFaces()) != 0 {
		t.Fatalf("the file without faces: %+v", p)
	}

	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	g0, _, _ := groupOf(t, s, img, 0)
	g1, _, _ := groupOf(t, s, img, 1)
	f0 := faceID(t, s, img)
	f1 := int64(count(t, s, `SELECT face_id FROM analysis.faces WHERE sha256 = $1 AND idx = 1`, img))
	ps = takeMediaPubs(t, s)
	p := lastPub(ps, topics.AnalysisMediaFaces, key)
	if p == nil {
		t.Fatalf("no record once the faces were matched: %+v", ps)
	}
	m := p.msg.(*analysisv1.MediaFaces)
	v := m.GetVersion()
	if m.GetEventId() != fmt.Sprintf("%s:%d", key, v) || m.GetOwnerId() != "fb:post:1" || m.GetOwnerKind() != "post" ||
		m.GetPlatform() != "fb" || m.GetAccountId() != "fb:account:9" || m.GetType() != contentv1.MediaType_MEDIA_TYPE_IMAGE ||
		m.GetRole() != contentv1.MediaRole_MEDIA_ROLE_CONTENT || m.GetFrames() != 1 || m.GetFacesFound() != 3 ||
		m.GetSkipped().GetSmall() != 1 || m.GetDetector() != "yunet-2023mar" || len(m.GetFaces()) != 2 {
		t.Fatalf("media record: %v", m)
	}
	a, b := m.GetFaces()[0], m.GetFaces()[1]
	if a.GetFaceId() != fmt.Sprintf("face:%d", f0) || a.GetGroupId() != fmt.Sprintf("fg:%d", g0) ||
		a.GetMatch() != analysisv1.FaceMatch_FACE_MATCH_UNKNOWN || a.GetPersonId() != "" || a.GetCropKey() != img+"/0.jpg" ||
		!near(a.GetLeft(), 0.1) || !near(a.GetTop(), 0.1) || !near(a.GetWidth(), 0.2) || !near(a.GetHeight(), 0.5) {
		t.Fatalf("first face: %v", a)
	}
	// The second box runs past the image's edges: cut at them.
	if b.GetGroupId() != fmt.Sprintf("fg:%d", g1) || !near(b.GetLeft(), 0.9) || !near(b.GetWidth(), 0.1) ||
		!near(b.GetTop(), 0.6) || !near(b.GetHeight(), 0.4) {
		t.Fatalf("second face: %v", b)
	}
	if again := takeMediaPubs(t, s); len(again) != 0 {
		t.Fatalf("a second round with nothing changed sent %d records", len(again))
	}

	// The second face marked not a face: dropped and counted.
	mustAct(t, s, FaceAction{Kind: FaceActNotFace, Face: f1})
	m = lastPub(takeMediaPubs(t, s), topics.AnalysisMediaFaces, key).msg.(*analysisv1.MediaFaces)
	if len(m.GetFaces()) != 1 || m.GetSkipped().GetNotFace() != 1 || m.GetFacesFound() != 3 || m.GetVersion() != v+1 {
		t.Fatalf("after not_face: %v", m)
	}

	// The first face's group defined as a person: linked through its group
	// (readers take the group's person).
	mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: g0, Name: "Person Eleven"})
	m = lastPub(takeMediaPubs(t, s), topics.AnalysisMediaFaces, key).msg.(*analysisv1.MediaFaces)
	if f := m.GetFaces()[0]; f.GetMatch() != analysisv1.FaceMatch_FACE_MATCH_LINKED || f.GetPersonId() != "" || m.GetVersion() != v+2 {
		t.Fatalf("after define: %v", m)
	}
	// Linked on its own to someone else, by an entity's user (as F5's
	// face-level link will): its person, with the link waiting for our team.
	p2 := mustAct(t, s, FaceAction{Kind: FaceActPersonAdd, Name: "Person Two"}).Person
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.faces SET person_id = $2, link_entity = 'acme' WHERE face_id = $1`, f0, p2); err != nil {
		t.Fatal(err)
	}
	m = lastPub(takeMediaPubs(t, s), topics.AnalysisMediaFaces, key).msg.(*analysisv1.MediaFaces)
	if f := m.GetFaces()[0]; f.GetPersonId() != fmt.Sprintf("person:%d", p2) || f.GetLinkEntityId() != "acme" ||
		f.GetLinkReview() != analysisv1.LinkReview_LINK_REVIEW_PENDING {
		t.Fatalf("a face linked on its own: %v", m)
	}

	// An erasure's replacement account (D-098 E2): the record again, under it.
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET source_id = 'fb:account:99' WHERE media_id = $1`, key); err != nil {
		t.Fatal(err)
	}
	if m := lastPub(takeMediaPubs(t, s), topics.AnalysisMediaFaces, key).msg.(*analysisv1.MediaFaces); m.GetAccountId() != "fb:account:99" {
		t.Fatalf("after the account was replaced: %v", m)
	}

	// A video's best face, in the third of three frames checked.
	ms := int64(2000)
	contractFile(t, s, "fb:media:2", "video", FaceFile{Width: 100, Height: 100, Frames: 3, Found: 2, Duplicate: 1},
		StoredFace{Frame: 2, FrameMS: &ms, Box: [4]float32{10, 10, 20, 20}, Vector: personFace(13, 1)})
	// fbs's own media: no record.
	storeAt(t, s, "fb:page:1", 14)
	fbs := fmt.Sprintf("m%d", testFileN)
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	ps = takeMediaPubs(t, s)
	if p := lastPub(ps, topics.AnalysisMediaFaces, fbs); p != nil {
		t.Fatalf("fbs's own media went out: %v", p.msg)
	}
	vid := lastPub(ps, topics.AnalysisMediaFaces, "fb:media:2")
	if vid == nil {
		t.Fatalf("no video record: %+v", ps)
	}
	if m := vid.msg.(*analysisv1.MediaFaces); m.GetType() != contentv1.MediaType_MEDIA_TYPE_VIDEO || m.GetFrames() != 3 ||
		m.GetSkipped().GetDuplicate() != 1 || len(m.GetFaces()) != 1 || m.GetFaces()[0].GetFrame() != 2 || m.GetFaces()[0].GetFrameMs() != 2000 {
		t.Fatalf("video record: %v", m)
	}

	// Its job gone, as an erased account's pictures' are: a tombstone.
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.media_jobs WHERE media_id = $1`, key); err != nil {
		t.Fatal(err)
	}
	ps = takeMediaPubs(t, s)
	if tb := lastPub(ps, topics.AnalysisMediaFaces, key); tb == nil || tb.msg != nil {
		t.Fatalf("media item gone: %+v, want a tombstone", tb)
	}
	if again := takeMediaPubs(t, s); len(again) != 0 {
		t.Fatalf("after the tombstone, a second round sent %d records", len(again))
	}
}

// statements counts what is sent to the database.
type statements struct{ n atomic.Int64 }

func (c *statements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (*statements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestPublishFacesAsksOnce: a round asks the database as often for sixty
// media items as for three, the contract's, fbs's posts' and commenters' own
// pictures alike: asked for each, a busy server answers more slowly than
// pictures come (25 Dec, 48 a second). A file announced on both topics has
// one key: its records go out one after the other, each at a later version.
func TestPublishFacesAsksOnce(t *testing.T) {
	s := facesStore(t)
	s.FBResults = true
	ctx := context.Background()
	counter := &statements{}
	pc := s.DB.Config()
	pc.ConnConfig.Tracer = counter
	counted, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	defer counted.Close()
	n := 0
	add := func(media, owner, ack string) {
		t.Helper()
		n++
		source := fmt.Sprintf("fb:account:%d", n)
		if ack == core.AckFB {
			source = fmt.Sprintf("fb:page:%d", n)
		}
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.media_jobs (media_id, owner_content_id, platform, source_id, kind, role, bucket, key, ack_format, state)
			VALUES ($1, $2, 'facebook', $3, 'image', 'content', 'media', $1, $4, 'done')`, media, owner, source, ack); err != nil {
			t.Fatal(err)
		}
		testFileN++
		if _, err := s.StoreFaces(ctx, FaceFile{SHA256: fmt.Sprintf("%064x", testFileN), Status: FacesChecked, Detector: "d", Embedder: "sface-2021dec",
			Width: 100 + n, Height: 100, Frames: 1}, nil, core.MediaJob{MediaID: media, OwnerContentID: owner, Platform: "facebook", Kind: "image"}); err != nil {
			t.Fatal(err)
		}
	}
	round := func(each int) int64 {
		t.Helper()
		for range each {
			add("fb:media:"+uuid.NewString(), "fb:post:1", core.AckContract)
			add(uuid.NewString(), "fb:post:2", core.AckFB)
			add(uuid.NewString(), fmt.Sprintf("fb:page:%d", n+1), core.AckFB) // a commenter's own picture
		}
		db := s.DB
		s.DB = counted
		defer func() { s.DB = db }()
		before := counter.n.Load()
		st, err := s.PublishFaces(ctx, 1000)
		if err != nil || st.Records[facePubMedia] != 2*each {
			t.Fatalf("%d records %v, want %d", st.Records[facePubMedia], err, 2*each)
		}
		return counter.n.Load() - before
	}
	few, many := round(1), round(20)
	if few != many {
		t.Errorf("%d statements for 3 media items, %d for 60: want the same", few, many)
	}
	if left := count(t, s, `SELECT count(*) FROM analysis.face_media WHERE fb_result = $1`, FBNotFollowed); left != 21 {
		t.Errorf("%d commenters' pictures left out, want 21", left)
	}

	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.outbox`); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	add("fb:media:"+id, "fb:post:1", core.AckContract)
	add(id, "fb:post:1", core.AckFB)
	ps := takeMediaPubs(t, s)
	if len(ps) != 2 || ps[0].key != ps[1].key ||
		ps[1].msg.(*analysisv1.MediaFaces).GetVersion() <= ps[0].msg.(*analysisv1.MediaFaces).GetVersion() {
		t.Errorf("one file on both topics: %+v, want two records of one key, the second at a later version", ps)
	}
}

// TestWithdrawnPersonHasNoName: a person whose naming was undone goes out
// without the name, and with it again once the undo is undone; one merged
// into another keeps it, as the merge may be undone.
func TestWithdrawnPersonHasNoName(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	strict := testMatch
	strict.Join, strict.JoinOne = 0.999, 0.999
	shas := storePeople(t, s, []int{1}, []int{5})
	if _, err := s.MatchFaces(ctx, strict, 100); err != nil {
		t.Fatal(err)
	}
	record := func(person int64) *analysisv1.Person {
		t.Helper()
		p := lastPub(takeFacePubs(t, s), topics.AnalysisPersons, fmt.Sprintf("person:%d", person))
		if p == nil || p.msg == nil {
			t.Fatalf("no record of person %d", person)
		}
		return p.msg.(*analysisv1.Person)
	}
	g1, _, _ := groupOf(t, s, shas[0], 0)
	g2, _, _ := groupOf(t, s, shas[1], 0)
	one := mustAct(t, s, FaceAction{ID: "name", Kind: FaceActDefine, Group: g1, Name: "Person One"}).Person
	mustAct(t, s, FaceAction{ID: "undo", Kind: FaceActUndo, Undo: "name"})
	if p := record(one); p.GetName() != withdrawnName || p.GetWithdrawnAt() == nil {
		t.Fatalf("naming undone: name %q, withdrawn %v; want the name gone, withdrawn", p.GetName(), p.GetWithdrawnAt())
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: "undo"})
	if p := record(one); p.GetName() != "Person One" || p.GetWithdrawnAt() != nil {
		t.Fatalf("naming restored: name %q, withdrawn %v", p.GetName(), p.GetWithdrawnAt())
	}
	two := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: g2, Name: "Person Two"}).Person
	mustAct(t, s, FaceAction{Kind: FaceActMergePersons, Person: one, IntoPerson: two})
	if p := record(one); p.GetName() != "Person One" || p.GetMergedInto() == "" {
		t.Fatalf("merged: name %q, into %q; want both", p.GetName(), p.GetMergedInto())
	}
}
