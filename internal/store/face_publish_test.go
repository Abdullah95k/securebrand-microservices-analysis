package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// facePub is one face record taken from the outbox.
type facePub struct {
	topic, key string
	msg        proto.Message // nil: a tombstone
}

// takeFacePubs runs the publish job and takes the face records it wrote
// from the outbox, each checked against the contract (production mode).
func takeFacePubs(t *testing.T, s *Store) []facePub {
	t.Helper()
	ctx := context.Background()
	if _, err := s.PublishFaces(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB.Query(ctx, `DELETE FROM analysis.outbox WHERE topic = ANY($1) RETURNING id, topic, key, payload`,
		[]string{topics.AnalysisPersons, topics.AnalysisFaceGroups, topics.AnalysisFaceProposals})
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
