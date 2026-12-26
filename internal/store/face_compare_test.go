package store

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// drawnFace is a face of a made-up person: a direction of their own with
// noise beside it. Two of one person are about 1/(1+noise²) alike.
func drawnFace(rnd *rand.Rand, person []float32, noise float64) []float32 {
	v := make([]float32, len(person))
	for i := range v {
		v[i] = person[i] + float32(rnd.NormFloat64()*noise/math.Sqrt(float64(len(v))))
	}
	return unit(v)
}

func unit(v []float32) []float32 {
	n := float32(math.Sqrt(float64(likeness(v, v))))
	for i := range v {
		v[i] /= n
	}
	return v
}

func drawnPerson(rnd *rand.Rand, dims int) []float32 {
	v := make([]float32, dims)
	for i := range v {
		v[i] = float32(rnd.NormFloat64())
	}
	return unit(v)
}

// TestLikeHist: the line of a share of mistakes, and the share at a line.
func TestLikeHist(t *testing.T) {
	var h likeHist
	for i := range 1000 {
		h.add(float32(i)/1000, 1)
	}
	line := h.line(0.01)
	if over := h.over(line); over != 10 || line <= 0.989 || line > 0.99 {
		t.Fatalf("1 in 100 of 1,000: line %v with %d above, want 10 from 0.99", line, over)
	}
	if n := h.over(h.line(0)); n != 0 {
		t.Fatalf("no mistakes at all: %d above", n)
	}
	h.add(0.995, -1)
	if h.pairs != 999 || h.over(0.99) != 9 {
		t.Fatalf("one taken out: %d pairs, %d above", h.pairs, h.over(0.99))
	}
	for i := range likeBins {
		if got := likeBin(float32(float64(i)/likeBins*2 - 1)); got != i {
			t.Fatalf("the line of step %d falls into step %d", i, got)
		}
	}
	var none likeHist
	if none.over(0.5) != 0 || none.share(0.5) != 0 {
		t.Fatal("no pairs: want 0")
	}
}

// TestFaceMeasure: two models on made-up faces, one with less noise. It
// finds more of one person's pairs at the same share of mistakes, and
// spreads a person over fewer groups; the counts are those of the sample.
func TestFaceMeasure(t *testing.T) {
	rnd := rand.New(rand.NewPCG(7, 7))
	const dims, accounts, people, each, noise = 64, 900, 12, 6, 1.3
	var faces []compareFace
	var today, better [][]float32
	add := func(f compareFace, who []float32, noise float64) {
		f.id = int64(len(faces) + 1)
		f.live = drawnFace(rnd, who, noise)
		faces, today = append(faces, f), append(today, f.live)
		better = append(better, drawnFace(rnd, who, noise/2))
	}
	for i := range accounts {
		add(compareFace{account: true, half: i % 2, side: 100, picture: fmt.Sprint("a", i)}, drawnPerson(rnd, dims), noise)
	}
	for i := range 300 { // pictures of two people
		for range 2 {
			add(compareFace{half: i % 2, side: 60, picture: fmt.Sprint("p", i)}, drawnPerson(rnd, dims), noise)
		}
	}
	for p := range people {
		who := drawnPerson(rnd, dims)
		for i := range each {
			add(compareFace{person: 10 + p, half: i % 2, side: []float32{50, 100, 300}[i%3], picture: fmt.Sprint("w", p, "-", i)}, who, noise)
		}
	}
	// Copies count nowhere: an account's picture again, and one person's.
	for _, i := range []int{0, len(faces) - 1} {
		f := faces[i]
		f.id, f.picture = int64(len(faces)+1), f.picture+"copy"
		faces, today, better = append(faces, f), append(today, today[i]), append(better, better[i])
	}

	p := FaceMatchParams{Join: 0.5, JoinOne: 0.55, JoinMean: 0.4, Neighbours: 10}
	m := newFaceMeasure(faces, p)
	ms := make([]float32, len(faces))
	for i := range ms {
		ms[i] = float32(i % 3)
	}
	if err := m.add("today", today, ms); err != nil {
		t.Fatal(err)
	}
	if err := m.add("better", better, ms); err != nil {
		t.Fatal(err)
	}
	if err := m.add("mixed", append(slices.Clone(better[1:]), []float32{1}), ms); err == nil {
		t.Fatal("vectors of two lengths measured")
	}
	var out FaceComparison
	m.finish(&out)
	if a := out.Accounts; a.SetOn != 451*450/2-1 || a.CheckedOn != 450*449/2 {
		t.Errorf("accounts' pairs: %+v", a)
	}
	if p := out.Pictures; p.SetOn != 150 || p.CheckedOn != 150 {
		t.Errorf("one picture's pairs: %+v", p)
	}
	// 6 pictures and a copy of the last: 15 pairs a person, and 5 more.
	if out.Copies != 2 || out.People != people || out.SamePerson != people*15+5 || out.Faces != len(faces) {
		t.Errorf("copies %d, people %d, their pairs %d", out.Copies, out.People, out.SamePerson)
	}
	// By the smaller face: of 6 (2 small, 2 middle, 2 large) 9, 5 and 1.
	if out.BySide[0] < people*9 || out.BySide[2] < people || out.BySide[0]+out.BySide[1]+out.BySide[2] != out.SamePerson {
		t.Errorf("by size: %v", out.BySide)
	}
	old, now := out.Models[0], out.Models[1]
	if old.AsLive < 0.9999 || now.AsLive > 0.9 || old.Dims != dims || old.Millis != 1 {
		t.Errorf("as live %v and %v, %d values, %v ms", old.AsLive, now.AsLive, old.Dims, old.Millis)
	}
	for i, rate := range FaceCompareRates {
		a, b := old.ByAccounts[i], now.ByAccounts[i]
		if want := i < 2; a.Enough != want || b.Enough != want { // 101,000 pairs carry 1 in 10,000
			t.Fatalf("%v: enough %v and %v, want %v", rate, a.Enough, b.Enough, want)
		}
		if old.ByPictures[i].Enough {
			t.Errorf("%v: 150 pairs in one picture called enough", rate)
		}
		if !a.Enough {
			continue
		}
		if a.Checked > 4*rate || a.Checked < rate/4 {
			t.Errorf("%v: %v on the other half", rate, a.Checked)
		}
		if b.Found < a.Found+0.2 || math.Abs(b.More-(b.Found-a.Found)) > 1e-9 || !b.Ranged || b.MoreLow <= 0 || b.MoreHigh < b.More {
			t.Errorf("%v: found %v, then %v (more %v, %v to %v)", rate, a.Found, b.Found, b.More, b.MoreLow, b.MoreHigh)
		}
		if a.More != 0 || a.MoreLow != 0 || a.Low > a.Found || a.High < a.Found {
			t.Errorf("%v: today beside itself %+v", rate, a)
		}
	}
	g, h := old.Groups, now.Groups
	if g.Join != p.Join || h.Join == p.Join {
		t.Errorf("the lines: today's %v stay, the other model's (%v) follow", g.Join, h.Join)
	}
	if h.Spread >= g.Spread || h.UpToThree != people || g.Groups <= h.Groups || h.Mixed != 0 {
		t.Errorf("groups: today %+v, better %+v", g, h)
	}
}

// TestFaceMeasureGroups: the groups made in memory are the matcher's.
func TestFaceMeasureGroups(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	rnd := rand.New(rand.NewPCG(3, 3))
	var who [][]float32
	for range 12 {
		who = append(who, drawnPerson(rnd, FaceDims))
	}
	for i := range 60 {
		var faces []StoredFace
		sha := fmt.Sprintf("%064x", 5000+i)
		person := rnd.IntN(len(who))
		for j := range 1 + i%2 { // every second picture shows one person twice
			faces = append(faces, StoredFace{Index: j, Box: [4]float32{0, 0, 100, 100}, Score: 0.9, Quality: 0.5, Embedder: "sface-2021dec",
				Vector: drawnFace(rnd, who[person], 0.65), CropKey: fmt.Sprint(sha, j)})
		}
		f := FaceFile{SHA256: sha, Status: FacesChecked, Embedder: "sface-2021dec", Frames: 1, Found: len(faces), Kept: len(faces)}
		if _, err := s.StoreFaces(ctx, f, faces, faceJob(fmt.Sprint("m", i), "fb:post:1", "fb:page:1")); err != nil {
			t.Fatal(err)
		}
	}
	st, err := s.MatchFaces(ctx, testMatch, 1000)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB.Query(ctx, `SELECT face_id, sha256, vector::real[], group_id FROM analysis.faces ORDER BY face_id`)
	if err != nil {
		t.Fatal(err)
	}
	var faces []compareFace
	var vec [][]float32
	sizes := map[int64]int{}
	for rows.Next() {
		var f compareFace
		var g int64
		if err := rows.Scan(&f.id, &f.picture, &f.live, &g); err != nil {
			t.Fatal(err)
		}
		faces, vec = append(faces, f), append(vec, f.live)
		sizes[g]++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := FaceModelGroups{Join: testMatch.Join, JoinOne: testMatch.JoinOne, JoinMean: testMatch.JoinMean, Groups: len(sizes), SamePicture: st.SamePicture}
	for _, n := range sizes {
		want.Largest = max(want.Largest, n)
		if n > 1 {
			want.Shared++
			want.InShared += n
		}
	}
	got := newFaceMeasure(faces, testMatch).groups(vec, testMatch)
	if got != want || want.Shared < 5 || want.SamePicture == 0 {
		t.Fatalf("in memory %+v, the matcher %+v", got, want)
	}
}

// TestSampleFaces: the sample is chosen once, whole pictures and one face
// an account, the people given by eye on top; vectors are kept by model and
// go with their face; the comparison reads those with every model's.
func TestSampleFaces(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	if _, err := s.CompareFaces(ctx, "1", nil, testMatch); err == nil {
		t.Fatal("no models: want an error")
	}
	// Eight accounts (one with two pictures, one picture shared by two
	// accounts), three pictures of two faces, one face marked as none.
	n := 0
	profile := func(person int, accounts ...string) string {
		sha := storePeople(t, s, []int{person})[0]
		for _, a := range accounts {
			n++
			id := fmt.Sprint("profile", n)
			if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.media_jobs (media_id, owner_content_id, platform, kind, role, bucket, key, ack_format, state)
				VALUES ($1, $2, 'tiktok', 'image', 'profile_picture', 'b', 'k', 'content', 'done')`, id, a); err != nil {
				t.Fatal(err)
			}
			if err := s.LinkFaceMedia(ctx, sha, core.MediaJob{MediaID: id, Platform: "tiktok", OwnerContentID: a, Kind: "image"}); err != nil {
				t.Fatal(err)
			}
		}
		return sha
	}
	profile(1, "tiktok:user:1")
	profile(1, "tiktok:user:1")
	profile(2, "tiktok:user:2", "tiktok:user:3")
	for i := 4; i <= 8; i++ {
		profile(i, fmt.Sprint("tiktok:user:", i))
	}
	none := profile(9, "tiktok:user:9")
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.faces SET match = 'not_face' WHERE sha256 = $1`, none); err != nil {
		t.Fatal(err)
	}
	storePeople(t, s, []int{20, 21}, []int{22, 23}, []int{24, 25}) // pictures of two
	own := storePeople(t, s, []int{30}, []int{30}, []int{31})      // posts of one: in no part
	ids := func(shas ...string) (out []int64) {
		for _, sha := range shas {
			var id int64
			if err := s.DB.QueryRow(ctx, `SELECT face_id FROM analysis.faces WHERE sha256 = $1`, sha).Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		return out
	}

	st, err := s.SampleFaces(ctx, "1", "sface-2021dec", 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := (FaceSample{New: true, Faces: 13, Accounts: 7}); st != want {
		t.Fatalf("sample %+v, want %+v", st, want)
	}
	storePeople(t, s, []int{26, 27})
	people := [][]int64{ids(own[0], own[1]), append(ids(own[2]), 1<<40)}
	if st, err = s.SampleFaces(ctx, "1", "sface-2021dec", 100, people); err != nil {
		t.Fatal(err)
	}
	if want := (FaceSample{Faces: 16, Accounts: 7, People: 2, OfPeople: 3, NotFound: 1}); st != want {
		t.Fatalf("again, with people %+v, want %+v", st, want)
	}
	small, err := s.SampleFaces(ctx, "small", "sface-2021dec", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if small.Faces != 10 || small.Accounts != 6 {
		t.Fatalf("a sample of 10: %+v, want 6 of accounts and 4 of pictures", small)
	}

	models := []string{"sface-2021dec", "other"}
	todo, err := s.CompareTodo(ctx, "1", models, 0, 100)
	if err != nil || len(todo) != 16 || !slices.Equal(todo[0].Missing, models) || todo[0].CropKey == "" {
		t.Fatalf("to do: %d (%v), first %+v", len(todo), err, todo[0])
	}
	for i, c := range todo {
		var v []float32
		if err := s.DB.QueryRow(ctx, `SELECT vector::real[] FROM analysis.faces WHERE face_id = $1`, c.Face).Scan(&v); err != nil {
			t.Fatal(err)
		}
		switch i {
		case 0:
			err = s.CompareUnreadable(ctx, "1", c.Face)
		case 1:
			err = s.StoreCompareVectors(ctx, "1", c.Face, map[string][]float32{"other": v}, map[string]float64{"other": 5})
		default:
			err = s.StoreCompareVectors(ctx, "1", c.Face, map[string][]float32{"sface-2021dec": v, "other": v[:64]},
				map[string]float64{"sface-2021dec": 2, "other": 5})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	left, err := s.CompareTodo(ctx, "1", models, 0, 100)
	if err != nil || len(left) != 1 || left[0].Face != todo[1].Face || !slices.Equal(left[0].Missing, []string{"sface-2021dec"}) {
		t.Fatalf("left: %+v (%v)", left, err)
	}
	if left, err = s.CompareTodo(ctx, "1", models, todo[1].Face, 100); err != nil || len(left) != 0 {
		t.Fatalf("after it: %+v (%v)", left, err)
	}
	got, err := s.CompareFaces(ctx, "1", models, testMatch)
	if err != nil {
		t.Fatal(err)
	}
	if got.Chosen != 16 || got.Unreadable != 1 || got.Faces != 14 || len(got.Models) != 2 || got.Models[0].Millis != 2 || got.Models[1].Millis != 5 ||
		got.Models[0].AsLive < 0.999 || got.Models[1].Dims != 64 || got.Models[1].AsLive != 0 {
		t.Fatalf("compared: %+v", got)
	}

	// A face that goes takes its vectors here along.
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.face_files WHERE sha256 = $1`, own[0]); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_compare_vectors WHERE face_id = $1`, people[0][0]); n != 0 {
		t.Fatalf("%d vectors of a deleted face", n)
	}
	if err := s.StoreCompareVectors(ctx, "1", people[0][0], map[string][]float32{"other": {1}}, nil); err != nil {
		t.Fatalf("a face deleted meanwhile: %v", err)
	}
}
