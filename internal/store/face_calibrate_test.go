package store

import (
	"context"
	"testing"
)

// TestFaceRates: the error rates at each threshold, and the recommended
// thresholds.
func TestFaceRates(t *testing.T) {
	var same, diff []float32
	for i := 0; i < 100; i++ {
		same = append(same, 0.6+float32(i)/1000) // 0.600 to 0.699
		diff = append(diff, float32(i)/400)      // 0 to 0.2475
	}
	rates := faceRates(same, diff)
	if len(rates) != 25 || rates[0].Threshold != 0.2 || rates[24].Threshold < 0.799 {
		t.Fatalf("thresholds %v..%v (%d)", rates[0].Threshold, rates[len(rates)-1].Threshold, len(rates))
	}
	at := func(th float32) FaceThresholdRate {
		for _, r := range rates {
			if r.Threshold > th-0.001 && r.Threshold < th+0.001 {
				return r
			}
		}
		t.Fatalf("no threshold %v", th)
		return FaceThresholdRate{}
	}
	if r := at(0.2); r.FalseMatch != 0.2 || r.FalseNonMatch != 0 {
		t.Fatalf("at 0.2: %+v: want 20%% of different people matched, none missed", r)
	}
	if r := at(0.65); r.FalseMatch != 0 || r.FalseNonMatch != 0.5 {
		t.Fatalf("at 0.65: %+v: want none matched, half missed", r)
	}
	possible, link := recommendThresholds(rates)
	if possible < 0.599 || possible > 0.601 || link < 0.249 || link > 0.251 {
		t.Fatalf("recommended possible %v, link %v: want 0.6 and 0.25", possible, link)
	}
	if median(same) < 0.649 || median(same) > 0.651 || median(nil) != 0 {
		t.Fatalf("median %v", median(same))
	}
}

// TestCalibrateFaces: pairs of one known person's linked faces are the
// same person; of two people's, different; a rejected possible match is a
// hard case. Too few pairs: rates, no recommendation. Nothing changes.
func TestCalibrateFaces(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	if c, err := s.CalibrateFaces(ctx, "", 100); err != nil || c.Embedder != "" || c.Same != 0 {
		t.Fatalf("no faces: %+v %v", c, err)
	}
	shas := storePeople(t, s, []int{1}, []int{1}, []int{1}, []int{2}, []int{2}, []int{3})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	g1, _, _ := groupOf(t, s, shas[0], 0)
	g2, _, _ := groupOf(t, s, shas[3], 0)
	p1 := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: g1, Name: "Person One"}).Person
	mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: g2, Name: "Person Two"})
	// Person three's face proposed as person one, and rejected.
	var prop int64
	if err := s.DB.QueryRow(ctx, `INSERT INTO analysis.face_proposals (kind, face_id, person_id, score)
		SELECT 'possible_match', face_id, $1, 0.4 FROM analysis.faces WHERE sha256 = $2 RETURNING proposal_id`, p1, shas[5]).Scan(&prop); err != nil {
		t.Fatal(err)
	}
	mustAct(t, s, FaceAction{Kind: FaceActReject, Proposal: prop})
	before := count(t, s, `SELECT count(*) FROM analysis.face_actions`)

	c, err := s.CalibrateFaces(ctx, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	// Person one: 3 faces, 3 pairs; person two: 2 faces, 1 pair. Different:
	// 3 x 2 = 6, and the rejected match.
	if c.Embedder != "sface-2021dec" || c.Persons != 2 || c.Same != 4 || c.Different != 7 || c.Hard != 1 {
		t.Fatalf("%+v: want embedder sface-2021dec, 2 people, 4 same, 7 different, 1 hard", c)
	}
	if c.SameMedian < 0.95 || c.DiffMedian > 0.05 || c.Enough || c.Possible != 0 || c.Link != 0 {
		t.Fatalf("%+v: want the same person alike, different people not, and no recommendation from so few", c)
	}
	if r := c.Rates[0]; r.FalseMatch != 0 || r.FalseNonMatch != 0 {
		t.Fatalf("at %v: %+v", r.Threshold, r)
	}
	if c, err := s.CalibrateFaces(ctx, "", 2); err != nil || c.Same != 2 || c.Different != 3 {
		t.Fatalf("at most 2 pairs of each kind: %+v %v (the rejected matches come on top)", c, err)
	}
	if c, err := s.CalibrateFaces(ctx, "other", 100); err != nil || c.Same != 0 || c.Different != 0 {
		t.Fatalf("another embedder's faces: %+v %v", c, err)
	}
	if _, err := s.CalibrateFaces(ctx, "", 0); err == nil {
		t.Fatal("0 pairs accepted")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_actions`); n != before {
		t.Fatalf("%d actions after the calibration, %d before", n, before)
	}
}

// TestCalibrateRejectedGroup: a possible match of a whole group (what a
// naming brings, of the groups held already) counts as a hard case when our
// team rejects it, measured by the group's cover face.
func TestCalibrateRejectedGroup(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := storePeople(t, s, []int{1}, []int{1}, []int{2}, []int{2})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	g1, _, _ := groupOf(t, s, shas[0], 0)
	g2, _, _ := groupOf(t, s, shas[2], 0)
	person := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: g1, Name: "Person One"}).Person
	propose := func() (id int64) {
		t.Helper()
		if err := s.DB.QueryRow(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, person_id, score)
			VALUES ('possible_match', $1, $2, 0.4) RETURNING proposal_id`, g2, person).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	hard := func() int {
		t.Helper()
		c, err := s.CalibrateFaces(ctx, "", 100)
		if err != nil {
			t.Fatal(err)
		}
		if c.Different != c.Hard {
			t.Fatalf("%+v: one person known, so only rejected matches are of different people", c)
		}
		return c.Hard
	}
	mustAct(t, s, FaceAction{ID: "no", Kind: FaceActReject, Proposal: propose()})
	if n := hard(); n != 1 {
		t.Fatalf("%d hard cases after a rejected group; want 1 (its cover face)", n)
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: "no"})
	if n := hard(); n != 0 {
		t.Fatalf("%d hard cases once the rejection is undone; want none", n)
	}
}
