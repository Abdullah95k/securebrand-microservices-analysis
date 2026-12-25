package store

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// takeBrandAnswers takes the answers queued, in order, each checked
// against the contract; a tombstone is nil.
func takeBrandAnswers(t *testing.T, s *Store) (keys []string, out []*analysisv1.TrackedBrandEntity) {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `WITH x AS (DELETE FROM analysis.outbox WHERE topic = $1 RETURNING id, key, payload)
		SELECT key, payload FROM x ORDER BY id`, topics.AnalysisTrackedBrandEntities)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		key string
		b   []byte
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x row, err error) { return x, r.Scan(&x.key, &x.b) })
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range got {
		keys = append(keys, x.key)
		if x.b == nil {
			out = append(out, nil)
			continue
		}
		var m analysisv1.TrackedBrandEntity
		if err := proto.Unmarshal(x.b, &m); err != nil {
			t.Fatal(err)
		}
		if err := conformance.TrackedBrandEntity(&m, conformance.Options{Production: true}); err != nil {
			t.Fatalf("answer: %v", err)
		}
		if x.key != m.GetBrandRef() {
			t.Fatalf("answer keyed %q, for %q", x.key, m.GetBrandRef())
		}
		out = append(out, &m)
	}
	return keys, out
}

func oneBrandAnswer(t *testing.T, s *Store) *analysisv1.TrackedBrandEntity {
	t.Helper()
	_, got := takeBrandAnswers(t, s)
	if len(got) != 1 || got[0] == nil {
		t.Fatalf("%d answers, want one", len(got))
	}
	return got[0]
}

type brandTest struct {
	t *testing.T
	s *Store
	n int
}

// brand makes a new record, each newer than the one before.
func (b *brandTest) brand(ref, name, en string, spellings ...string) Brand {
	b.n++
	slices.Sort(spellings)
	return Brand{Ref: ref, EventID: uuid.NewString(), SentAt: time.Unix(1_790_000_000+int64(b.n), 0), Type: "brand", Name: name, NameEN: en,
		Spellings: spellings}
}

// apply applies a record and returns its answer.
func (b *brandTest) apply(x Brand, want string) *analysisv1.TrackedBrandEntity {
	b.t.Helper()
	got, err := b.s.ApplyBrand(context.Background(), x)
	if err != nil {
		b.t.Fatal(err)
	}
	if got != want {
		b.t.Fatalf("a record: %s, want %s", got, want)
	}
	a := oneBrandAnswer(b.t, b.s)
	if a.GetBrandEventId() != x.EventID || a.GetBrandRef() != x.Ref {
		b.t.Fatal("the answer names another record")
	}
	return a
}

func (b *brandTest) registry() *entities.Registry {
	b.t.Helper()
	r, err := b.s.LoadRegistry(context.Background())
	if err != nil {
		b.t.Fatal(err)
	}
	return r
}

func brandStore(t *testing.T) *brandTest {
	s := testStore(t)
	if err := s.EnsureWindow(context.Background(), time.Now(), 0, 0); err != nil {
		t.Fatal(err)
	}
	seed := &entities.Seed{Entities: []entities.SeedEntity{
		{ID: "zain-iraq", Name: "Zain Iraq", NameAR: "زين العراق", Type: "brand", Aliases: []string{"شركة زين"}, Ambiguous: []string{"زين"}},
		{ID: "zain-group", Name: "Zain Group", Type: "organization"},
		{ID: "karbala", Name: "Karbala", NameAR: "كربلاء", Type: "place"},
		{ID: "asiacell", Name: "Asiacell", NameAR: "آسياسيل", Type: "brand"},
	}}
	if _, err := s.ImportSeed(context.Background(), seed, "seed"); err != nil {
		t.Fatal(err)
	}
	return &brandTest{t: t, s: s}
}

// TestTrackedBrandPlaced: which entity a brand is (contracts v1.17.0): one
// that has its name or English name as its own; a new one when nothing
// fits; our team's word for the rest.
func TestTrackedBrandPlaced(t *testing.T) {
	b := brandStore(t)
	for _, c := range []struct {
		what, name, en string
		spellings      []string
		state, id      string // id: "" when not linked, "?" for a random one
		nameAR         string
	}{
		{"by its Arabic name", "شركة زين", "", nil, BrandLinked, "zain-iraq", ""},
		{"by its English name, the other generic", "زين", "Zain Iraq", nil, BrandLinked, "zain-iraq", ""},
		{"with a clitic the entity's name hasn't", "الاسياسيل", "", nil, BrandLinked, "asiacell", ""},
		{"two entities fit", "Zain Iraq", "Zain Group", nil, BrandReview, "", ""},
		{"a brand and a place fit", "Asiacell", "Karbala", nil, BrandReview, "", ""},
		{"only a generic name", "زين", "", nil, BrandReview, "", ""},
		{"a place", "كربلاء", "", nil, BrandReview, "", ""},
		{"nothing fits but a spelling", "حلويات السلام", "Salam Sweets", []string{"asiacell"}, BrandReview, "", ""},
		{"new, with a sign in its name", "Karbala & Co", "", nil, BrandLinked, "karbala-co", ""},
		{"new", "مطعم الريف", "Al Reef Çafé", []string{"الريف"}, BrandLinked, "al-reef-cafe", "مطعم الريف"},
		{"new, only an Arabic name", "حلويات الورد", "", nil, BrandLinked, "?", "حلويات الورد"},
		{"new, its English name in Arabic letters", "افران المدينة", "المدينة للافران", nil, BrandLinked, "?", "افران المدينة"},
	} {
		x := b.brand(uuid.NewString(), c.name, c.en, c.spellings...)
		a := b.apply(x, c.state)
		if c.state != BrandLinked {
			if a.GetEntityId() != "" || a.GetState() != analysisv1.TrackedBrandState_TRACKED_BRAND_STATE_UNDER_REVIEW {
				t.Errorf("%s: %s", c.what, a.GetState())
			}
			continue
		}
		if c.id == "?" && !strings.HasPrefix(a.GetEntityId(), "brand-") || c.id != "?" && a.GetEntityId() != c.id {
			t.Errorf("%s: %q, want %q", c.what, a.GetEntityId(), c.id)
		}
		e, ok := b.registry().Get(a.GetEntityId())
		if !ok || c.nameAR != "" && e.NameAR != c.nameAR || e.Tracked {
			t.Errorf("%s: the registry has %+v", c.what, e)
		}
	}
	// The ID its name makes is an entity's of another name: a person knows.
	if _, err := b.s.DB.Exec(context.Background(), `INSERT INTO analysis.entities (entity_id, name, type) VALUES ('rose-shop', 'Warda', 'brand')`); err != nil {
		t.Fatal(err)
	}
	b.apply(b.brand(uuid.NewString(), "Rose Shop", ""), BrandReview)
}

// TestTrackedBrandRecords: a record that isn't newer is passed over; new
// spellings are answered and used, those gone are not; new names keep the
// entity unless they are another one's; one that fails the contract is
// refused only where no good one is held.
func TestTrackedBrandRecords(t *testing.T) {
	ctx := context.Background()
	b := brandStore(t)
	ref := uuid.NewString()
	first := b.brand(ref, "مطعم الريف", "Al Reef", "الريف", "reef")
	id := b.apply(first, BrandLinked).GetEntityId()
	since := oneSince(t, b, ref)
	for want, x := range map[string]Brand{BrandRepeated: first, BrandOlder: {Ref: ref, EventID: "old", SentAt: first.SentAt.Add(-time.Second),
		Type: "brand", Name: "Other"}} {
		if got, err := b.s.ApplyBrand(ctx, x); err != nil || got != want {
			t.Errorf("%s: %s %v", want, got, err)
		}
	}
	if err := b.s.RefuseBrandRecord(ctx, ref, "bad"); err != nil {
		t.Fatal(err)
	}
	if _, got := takeBrandAnswers(t, b.s); len(got) != 0 {
		t.Fatalf("%d answers for records passed over", len(got))
	}
	if got := b.registry().Link("", "reef"); got != id {
		t.Errorf("a reading's spelling links %q", got)
	}

	// New spellings, new names, and then another entity's name.
	a := b.apply(b.brand(ref, "مطعم الريف", "Al Reef", "alreef restaurant"), BrandLinked)
	if a.GetEntityId() != id || !a.GetKnownSince().AsTime().Equal(since) {
		t.Error("new spellings changed the entity, or since when it is known")
	}
	if r := b.registry(); r.Link("", "reef") != "" || r.Link("", "alreef restaurant") != id {
		t.Error("the spellings are not those of the newest record")
	}
	if a := b.apply(b.brand(ref, "Reef House", ""), BrandLinked); a.GetEntityId() != id {
		t.Error("a new name made another entity")
	}
	if a := b.apply(b.brand(ref, "Zain Iraq", "", "reef house"), BrandLinked); a.GetEntityId() != "zain-iraq" {
		t.Errorf("a brand renamed to an entity's name is %q", a.GetEntityId())
	}
	if _, ok := b.registry().Get(id); ok {
		t.Error("the entity made for it stays, though nothing names it")
	}
	if b.registry().Link("", "reef house") != "zain-iraq" {
		t.Error("its spellings didn't follow it")
	}

	// Never a good record: refused, then linked when one comes.
	bad := uuid.NewString()
	if err := b.s.RefuseBrandRecord(ctx, bad, "e1"); err != nil {
		t.Fatal(err)
	}
	if a := oneBrandAnswer(t, b.s); a.GetReason() != analysisv1.TrackedBrandRefusal_TRACKED_BRAND_REFUSAL_INVALID || a.GetBrandEventId() != "e1" {
		t.Errorf("a record that fails the contract: %s", a.GetReason())
	}
	if _, err := b.s.DecideBrand(ctx, bad, BrandChoice{New: true}); err == nil {
		t.Error("decided about a brand without a valid record")
	}
	b.apply(b.brand(bad, "Asiacell", ""), BrandLinked)
	if n, err := b.s.BrandStates(ctx); err != nil || n[BrandLinked] != 2 || len(n) != 1 {
		t.Errorf("states %v %v", n, err)
	}
}

func oneSince(t *testing.T, b *brandTest, ref string) time.Time {
	t.Helper()
	var at time.Time
	if err := b.s.DB.QueryRow(context.Background(), `SELECT e.created_at FROM analysis.tracked_brands JOIN analysis.entities e USING (entity_id)
		WHERE brand_ref = $1`, ref).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// TestTrackedBrandForgotten: a tombstone takes the brand, the spellings
// known only from it and its answer; an entity that a reading names, or
// that another brand is, stays.
func TestTrackedBrandForgotten(t *testing.T) {
	ctx := context.Background()
	b := brandStore(t)
	forget := func(ref string) {
		t.Helper()
		if err := b.s.ForgetBrand(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if keys, got := takeBrandAnswers(t, b.s); len(got) != 1 || got[0] != nil || keys[0] != ref {
			t.Fatalf("answers to a tombstone: %v", keys)
		}
	}
	refs := []string{uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()}
	one := b.apply(b.brand(refs[0], "Al Reef", "", "reef", "reefy"), BrandLinked).GetEntityId()
	if two := b.apply(b.brand(refs[1], "Al Reef", "", "reef", "reefo"), BrandLinked).GetEntityId(); two != one {
		t.Fatalf("a brand that comes twice is %q and %q", one, two)
	}
	forget(refs[0])
	if r := b.registry(); r.Link("", "reefy") != "" || r.Link("", "reef") != one || r.Link("", "reefo") != one {
		t.Error("the spellings left aren't those of the other brand")
	}
	// An answer that hasn't gone out never follows the tombstone.
	if _, err := b.s.ApplyBrand(ctx, b.brand(refs[1], "Al Reef", "")); err != nil {
		t.Fatal(err)
	}
	forget(refs[1])
	if _, ok := b.registry().Get(one); ok {
		t.Error("an entity nothing names stays")
	}
	forget(refs[1]) // again: safe

	named := b.apply(b.brand(refs[2], "Warda", "", "wardaty"), BrandLinked).GetEntityId()
	if m, err := b.s.UnnamedPortalEntities(ctx); err != nil || !m[named] || len(m) != 1 {
		t.Errorf("unnamed: %v %v", m, err)
	}
	if _, err := b.s.DB.Exec(ctx, `INSERT INTO analysis.entity_mentions (created_at, content_id, version, ord, day, platform, source_id, kind,
		entity_id, name, entity_type, sentiment) VALUES (now(), 'fb:comment:1', 1, 0, current_date, 'facebook', 'fb:page:1', 'comment', $1, 'Warda', 'brand', 'neutral')`,
		named); err != nil {
		t.Fatal(err)
	}
	if m, err := b.s.UnnamedPortalEntities(ctx); err != nil || len(m) != 0 {
		t.Errorf("named by a reading: %v %v", m, err)
	}
	forget(refs[2])
	if r := b.registry(); r.Link("", "Warda") != named || r.Link("", "wardaty") != "" {
		t.Error("an entity a reading names must stay with its name, without the portal's spellings")
	}
	b.apply(b.brand(refs[3], "Zain Iraq", "", "zainn"), BrandLinked)
	forget(refs[3])
	if r := b.registry(); r.Link("", "zainn") != "" || r.Link("", "شركة زين") != "zain-iraq" {
		t.Error("the registry's own entity lost a name, or kept the portal's spelling")
	}
	if n := count(t, b.s, `SELECT count(*) FROM analysis.tracked_brands`) + count(t, b.s, `SELECT count(*) FROM analysis.entity_aliases WHERE source = 'portal'`); n != 0 {
		t.Errorf("%d rows left of brands forgotten", n)
	}
}

// TestTrackedBrandTeam: our team's decision holds against later records,
// and a merge answers every brand it touches again, with the former ID.
func TestTrackedBrandTeam(t *testing.T) {
	ctx := context.Background()
	b := brandStore(t)
	decide := func(ref string, c BrandChoice, want string) *analysisv1.TrackedBrandEntity {
		t.Helper()
		got, err := b.s.DecideBrand(ctx, ref, c)
		if err != nil || got != want {
			t.Fatalf("decided %s, want %s: %v", got, want, err)
		}
		return oneBrandAnswer(t, b.s)
	}
	zain := uuid.NewString()
	b.apply(b.brand(zain, "زين", "", "zainoo"), BrandReview)
	rows, err := b.s.Brands(ctx, BrandReview, true)
	if err != nil || len(rows) != 1 || len(rows[0].Fits) != 1 || rows[0].Fits[0].EntityID != "zain-iraq" || rows[0].Fits[0].How != "generic name" {
		t.Fatalf("what it could be: %+v %v", rows, err)
	}
	for _, id := range []string{"karbala", "none", ""} {
		if _, err := b.s.DecideBrand(ctx, zain, BrandChoice{EntityID: id}); err == nil {
			t.Errorf("linked to %q", id)
		}
	}
	if a := decide(zain, BrandChoice{EntityID: "zain-iraq"}, BrandLinked); a.GetEntityId() != "zain-iraq" || len(a.GetFormerEntityIds()) != 0 {
		t.Error("our team's link isn't answered")
	}
	if a := b.apply(b.brand(zain, "Zain Group", ""), BrandLinked); a.GetEntityId() != "zain-iraq" {
		t.Error("a later record undid our team's link")
	}

	// No brand: it stays refused until its names change.
	place := uuid.NewString()
	b.apply(b.brand(place, "كربلاء", ""), BrandReview)
	if a := decide(place, BrandChoice{Refuse: true}, BrandRefused); a.GetReason() != analysisv1.TrackedBrandRefusal_TRACKED_BRAND_REFUSAL_NOT_A_BRAND {
		t.Errorf("refused as %s", a.GetReason())
	}
	b.apply(b.brand(place, "كربلاء", "", "karbala city"), BrandRefused)
	b.apply(b.brand(place, "Karbala Sweets", ""), BrandLinked)

	// A new one though others have its name: generic, as theirs is.
	shop := uuid.NewString()
	b.apply(b.brand(shop, "زين", ""), BrandReview)
	made := decide(shop, BrandChoice{New: true}, BrandLinked).GetEntityId()
	if r := b.registry(); made == "zain-iraq" || r.Link("", "زين") != "" || !r.Ambiguous("زين") {
		t.Error("a shop with a generic name takes it")
	}

	// Two entities that fit a brand become one: linked by itself, and the
	// brands of both are answered again.
	both := uuid.NewString()
	b.apply(b.brand(both, "Zain Iraq", "Zain Group"), BrandReview)
	if err := b.s.MergeEntity(ctx, "zain-iraq", "zain-group"); err != nil {
		t.Fatal(err)
	}
	keys, got := takeBrandAnswers(t, b.s)
	if len(got) != 2 {
		t.Fatalf("%d answers after the merge, want 2", len(got))
	}
	for i, a := range got {
		if a.GetEntityId() != "zain-group" || !slices.Equal(a.GetFormerEntityIds(), []string{"zain-iraq"}) || keys[i] != zain && keys[i] != both {
			t.Errorf("after the merge: %s former %v", a.GetState(), a.GetFormerEntityIds())
		}
	}
	if !b.registry().Ambiguous("زين") {
		t.Error("the merge made a generic name sure")
	}
	if err := b.s.MergeEntity(ctx, "zain-iraq", "asiacell"); err == nil {
		t.Error("an entity merged away was merged again")
	}
}

// TestTrackedBrandCandidates: a name readings found before, waiting for the
// entity review, is settled with the new entity, and its earlier mentions
// point at it. A person of that name isn't touched.
func TestTrackedBrandCandidates(t *testing.T) {
	ctx := context.Background()
	b := brandStore(t)
	if err := b.s.AddCandidates(ctx, []Candidate{{Surface: "Al Reef", Type: "organization", ContentID: "fb:comment:1"},
		{Surface: "Al Reef", Type: "person_public", ContentID: "fb:comment:2"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.DB.Exec(ctx, `INSERT INTO analysis.entity_mentions (created_at, content_id, version, ord, day, platform, source_id, kind,
		name, entity_type, sentiment) VALUES (now(), 'fb:comment:1', 1, 0, current_date, 'facebook', 'fb:page:1', 'comment', 'Al Reef', 'organization', 'neutral')`); err != nil {
		t.Fatal(err)
	}
	id := b.apply(b.brand(uuid.NewString(), "مطعم الريف", "Al Reef"), BrandLinked).GetEntityId()
	if n := count(t, b.s, `SELECT count(*) FROM analysis.entity_mentions WHERE entity_id = $1`, id); n != 1 {
		t.Errorf("%d earlier mentions point at it, want 1", n)
	}
	if n := count(t, b.s, `SELECT count(*) FROM analysis.entity_candidates WHERE type = 'organization' AND status = 'merged' AND resolved_entity_id = $1`, id); n != 1 {
		t.Error("the candidate still waits: the review would make the entity twice")
	}
	if n := count(t, b.s, `SELECT count(*) FROM analysis.entity_candidates WHERE type = 'person_public' AND status = 'pending'`); n != 1 {
		t.Error("a person's name was settled with the brand")
	}
}
