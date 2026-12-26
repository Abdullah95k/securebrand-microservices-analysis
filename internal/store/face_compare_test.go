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
			add(compareFace{who: [3]int{SameByEye: 10 + p, SameByPage: 1 + p/2}, half: i % 2, side: []float32{50, 100, 300}[i%3], picture: fmt.Sprint("w", p, "-", i)}, who, noise)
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
	// One pair is a copy; a few are mistakes both models make.
	if a := out.Accounts; a.SetOn+a.CheckedOn != 451*450/2-1+450*449/2-int64(out.Agreed[0]) || out.Agreed[0] > 20 {
		t.Errorf("accounts' pairs: %+v, agreed %v", a, out.Agreed)
	}
	if p := out.Pictures; p.SetOn+p.CheckedOn != 300-int64(out.Agreed[1]) || out.Agreed[1] > 2 {
		t.Errorf("one picture's pairs: %+v, agreed %v", p, out.Agreed)
	}
	// 6 pictures and a copy of the last: 15 pairs a person, and 5 more.
	// The copy is left out by eye and by page.
	eye, page := out.Same[SameByEye], out.Same[SameByPage]
	if out.Copies != 3 || eye.People != people || eye.Pairs != people*15+5 || out.Faces != len(faces) {
		t.Errorf("copies %d, by eye %+v", out.Copies, eye)
	}
	// Two people on each page: 12 pictures, 66 pairs.
	if page.People != people/2 || page.Pairs != people/2*66+11 || out.Same[SameByName] != (FaceSamePerson{}) {
		t.Errorf("by page %+v, by name %+v", page, out.Same[SameByName])
	}
	// By the smaller face: of 6 (2 small, 2 middle, 2 large) 9, 5 and 1.
	if n := eye.BySide; n[0] < people*9 || n[2] < people || n[0]+n[1]+n[2] != eye.Pairs {
		t.Errorf("by size: %v", n)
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
		// A page's pairs are half of two people: both find about half as
		// many, and the better one still more.
		for _, by := range []int{SameByEye, SameByPage} {
			a, b := a.Same[by], b.Same[by]
			if b.Found < a.Found+0.1 || math.Abs(b.More-(b.Found-a.Found)) > 1e-9 || !b.Ranged || b.MoreLow <= 0 || b.MoreHigh < b.More {
				t.Errorf("%v, %d: found %v, then %+v", rate, by, a.Found, b)
			}
			if a.More != 0 || a.MoreLow != 0 || a.Low > a.Found || a.High < a.Found {
				t.Errorf("%v, %d: today beside itself %+v", rate, by, a)
			}
		}
		if e, p := b.Same[SameByEye].Found, b.Same[SameByPage].Found; p > e*0.65 || p < e*0.35 {
			t.Errorf("%v: by eye %v, by page %v", rate, e, p)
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

// TestFaceMeasureAgreed: accounts showing one public figure, and a collage
// of one person, are no mistakes of any model once all of them say so; a
// pair that one model alone takes for one person stays its mistake; a person
// known by name is no stranger to himself on two accounts.
func TestFaceMeasureAgreed(t *testing.T) {
	rnd := rand.New(rand.NewPCG(5, 5))
	const dims = 64
	var faces []compareFace
	var one, two [][]float32
	add := func(f compareFace, a, b []float32) {
		f.id, f.live, f.side = int64(len(faces)+1), a, 100
		faces, one, two = append(faces, f), append(one, a), append(two, b)
	}
	for i := range 900 {
		who := drawnPerson(rnd, dims)
		add(compareFace{account: true, half: i % 2, picture: fmt.Sprint("a", i)}, who, who)
	}
	figure := drawnPerson(rnd, dims)
	for i := range 3 { // 3 pairs
		add(compareFace{account: true, picture: fmt.Sprint("f", i)}, drawnFace(rnd, figure, 0.5), drawnFace(rnd, figure, 0.5))
	}
	alike := drawnPerson(rnd, dims)
	for i := range 2 { // for the first model alone
		add(compareFace{account: true, picture: fmt.Sprint("m", i)}, drawnFace(rnd, alike, 0.5), drawnPerson(rnd, dims))
	}
	for range 2 {
		add(compareFace{picture: "collage"}, drawnFace(rnd, figure, 0.5), drawnFace(rnd, figure, 0.5))
	}
	for i := range 2 {
		add(compareFace{account: true, who: [3]int{SameByName: 1}, picture: fmt.Sprint("n", i)}, drawnFace(rnd, figure, 0.5), drawnFace(rnd, figure, 0.5))
	}
	m := newFaceMeasure(faces, FaceMatchParams{Join: 0.5, JoinOne: 0.55, JoinMean: 0.4, Neighbours: 10})
	for name, vec := range map[string][][]float32{"one": one, "two": two} {
		if err := m.add(name, vec, make([]float32, len(vec))); err != nil {
			t.Fatal(err)
		}
	}
	var out FaceComparison
	m.finish(&out)
	left := map[[2]int]bool{}
	for _, c := range m.out[0] {
		left[[2]int{c.a, c.b}] = true
	}
	if !left[[2]int{900, 901}] || !left[[2]int{900, 902}] || !left[[2]int{901, 902}] || left[[2]int{903, 904}] {
		t.Errorf("left out: %v", m.out[0])
	}
	if out.Agreed[1] != 1 || out.Pictures.SetOn != 0 {
		t.Errorf("the collage: agreed %v, pairs %+v", out.Agreed, out.Pictures)
	}
	if n := len(m.halves[0]); n != 455 || out.Accounts.SetOn != int64(n*(n-1)/2-len(m.out[0])) || out.Same[SameByName].Pairs != 1 {
		t.Errorf("%d accounts, %+v, by name %+v", n, out.Accounts, out.Same[SameByName])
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

	st, err := s.SampleFaces(ctx, "1", "sface-2021dec", 100, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := (FaceSample{New: true, Faces: 13, Accounts: 7}); st != want {
		t.Fatalf("sample %+v, want %+v", st, want)
	}
	storePeople(t, s, []int{26, 27})
	people := [][]int64{ids(own[0], own[1]), append(ids(own[2]), 1<<40)}
	if st, err = s.SampleFaces(ctx, "1", "sface-2021dec", 100, 0, people); err != nil {
		t.Fatal(err)
	}
	if want := (FaceSample{Faces: 16, Accounts: 7, People: 2, OfPeople: 3, NotFound: 1}); st != want {
		t.Fatalf("again, with people %+v, want %+v", st, want)
	}
	small, err := s.SampleFaces(ctx, "small", "sface-2021dec", 10, 0, nil)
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

// TestSamplePages: a page counts with its profile picture and pictures of
// its posts of different days, each with one face; the people our team
// named count from eight pictures up, and are taken again at each start.
func TestSamplePages(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	n := 0
	link := func(sha, role, owner, page string) {
		t.Helper()
		n++
		id := fmt.Sprint("media", n)
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.media_jobs (media_id, owner_content_id, platform, kind, role, bucket, key, ack_format, state)
			VALUES ($1, $2, 'tiktok', 'image', $3, 'b', 'k', 'content', 'done')`, id, owner, role); err != nil {
			t.Fatal(err)
		}
		if err := s.LinkFaceMedia(ctx, sha, core.MediaJob{MediaID: id, Platform: "tiktok", SourceID: page, OwnerContentID: owner, Kind: "image"}); err != nil {
			t.Fatal(err)
		}
	}
	page := func(id string, own []int, posts map[string][][]int) { // pictures by the time of their post
		t.Helper()
		account := "tiktok:account:" + id
		link(storePeople(t, s, own)[0], "profile_picture", account, account)
		for at, pictures := range posts {
			n++
			post := fmt.Sprint("tiktok:post:", n)
			if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.content_index (content_id, created_at, text_hash, state) VALUES ($1, $2, '', 'analyzed')`, post, at); err != nil {
				t.Fatal(err)
			}
			for _, sha := range storePeople(t, s, pictures...) {
				link(sha, "", post, account)
			}
		}
	}
	const day1, late1, day2, day3 = "2026-12-01T09:00:00Z", "2026-12-01T20:59:00Z", "2026-12-01T21:01:00Z", "2026-12-03T09:00:00Z"
	page("1", []int{1}, map[string][][]int{day1: {{1}, {1}}, late1: {{1}}, day2: {{1}}, day3: {{1}, {1, 2}}}) // three days in Baghdad
	page("2", []int{3}, map[string][][]int{day1: {{3}}, late1: {{3}}})                                        // one day
	page("3", []int{4, 5}, map[string][][]int{day1: {{4}}, day3: {{4}}})                                      // two faces on its own picture
	page("4", []int{6}, map[string][][]int{day1: {{6}}, "2026-12-04T09:00:00Z": {{7}}, "2026-12-05T09:00:00Z": {{6}},
		"2026-12-06T09:00:00Z": {{6}}, "2026-12-07T09:00:00Z": {{6}}, "2026-12-08T09:00:00Z": {{6}}}) // more than four days

	st, err := s.SampleFaces(ctx, "1", "sface-2021dec", 1, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Pages != 2 || st.OfPages != 4+5 || st.Named != 0 {
		t.Fatalf("pages: %+v", st)
	}
	// Nine pictures of a named person, and seven of another; a client's own
	// link doesn't count.
	name := func(person int, by any, pictures int) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.persons (person_id, name) VALUES ($1, $2)`, person, fmt.Sprint("Person ", person)); err != nil {
			t.Fatal(err)
		}
		for range pictures {
			if _, err := s.DB.Exec(ctx, `UPDATE analysis.faces SET person_id = $2, match = 'linked', link_entity = $3 WHERE sha256 = $1`,
				storePeople(t, s, []int{person})[0], person, by); err != nil {
				t.Fatal(err)
			}
		}
	}
	name(40, nil, 9)
	name(41, nil, 7)
	name(42, "client", 9)
	again, err := s.SampleFaces(ctx, "1", "sface-2021dec", 1, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again.New || again.Pages != 2 || again.OfPages != 9 || again.Named != 1 || again.OfNamed != 9 {
		t.Fatalf("again: %+v", again)
	}
	if st, err = s.SampleFaces(ctx, "2", "sface-2021dec", 1, 1, nil); err != nil || st.Pages != 1 {
		t.Fatalf("one page: %+v (%v)", st, err)
	}
	if st, err = s.SampleFaces(ctx, "3", "sface-2021dec", 1, 0, nil); err != nil || st.Pages != 0 || st.OfNamed != 9 {
		t.Fatalf("no page: %+v (%v)", st, err)
	}
}
