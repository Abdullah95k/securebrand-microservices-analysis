package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// The brands the portal follows (portal.tracked_brands.v1, contracts
// v1.17.0), each tied to an entity of the registry and answered on
// analysis.tracked_brand_entities.v1. The code links a brand only when its
// name or English name is one entity's own, and makes a new entity only
// when nothing fits; the rest waits for our team. No name is logged, and
// no entity ID beside a brand_ref: an ID is usually made from a name.

// Brand is a record that passed the contract.
type Brand struct {
	Ref, EventID       string
	SentAt             time.Time
	Type, Name, NameEN string
	Spellings          []string
}

// A brand's states, as kept.
const (
	BrandLinked  = "linked"
	BrandReview  = "under_review"
	BrandRefused = "refused"
)

// What became of a record that changed nothing, or ended a brand.
const (
	BrandRepeated  = "repeated"  // the record held already
	BrandOlder     = "older"     // not newer than the one held
	BrandInvalid   = "invalid"   // fails the contract: refused, or passed over for the good one held
	BrandForgotten = "forgotten" // a tombstone
)

// BrandStateNames are the states, for the metrics.
var BrandStateNames = []string{BrandLinked, BrandReview, BrandRefused}

// Why a brand was refused, as kept, and who decided about it.
const (
	reasonInvalid   = "invalid"
	reasonNotABrand = "not_a_brand"
	byCode          = "code"
	byTeam          = "team"
)

var brandRefusals = map[string]analysisv1.TrackedBrandRefusal{
	reasonInvalid:   analysisv1.TrackedBrandRefusal_TRACKED_BRAND_REFUSAL_INVALID,
	reasonNotABrand: analysisv1.TrackedBrandRefusal_TRACKED_BRAND_REFUSAL_NOT_A_BRAND,
}

// brandEntityTypes are the entity types a brand can be. They count as one:
// a bank can be a brand or an organization.
var brandEntityTypes = []string{"brand", "product", "organization", "media_outlet"}

var trackedBrandEntityType = string(proto.MessageName((*analysisv1.TrackedBrandEntity)(nil)))

// heldBrand is a brand as kept.
type heldBrand struct {
	Brand
	Valid                       bool // a record passed the contract
	State, Reason, EntityID, By string
}

// lockRegistry has one transaction at a time change which entities there
// are: two at once could make the same entity twice.
func lockRegistry(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('analysis.entities'))`)
	return err
}

func brandHeld(ctx context.Context, tx pgx.Tx, ref string) (*heldBrand, error) {
	b := heldBrand{Brand: Brand{Ref: ref}}
	var sent *time.Time
	err := tx.QueryRow(ctx, `SELECT event_id, sent_at, type, name, name_en, spellings, state, reason, coalesce(entity_id, ''), decided_by
		FROM analysis.tracked_brands WHERE brand_ref = $1`, ref).
		Scan(&b.EventID, &sent, &b.Type, &b.Name, &b.NameEN, &b.Spellings, &b.State, &b.Reason, &b.EntityID, &b.By)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("tracked brand: %w", err)
	}
	if sent != nil {
		b.SentAt, b.Valid = *sent, true
	}
	return &b, nil
}

// names are the names a brand's entity is found by: its name, and its
// English name when that is in Latin letters.
func (b Brand) names() []string {
	out := []string{b.Name}
	if latinSpelled(b.NameEN) {
		out = append(out, b.NameEN)
	}
	return out
}

// spelled are its other spellings: they never find its entity.
func (b Brand) spelled() []string {
	out := slices.Clone(b.Spellings)
	if b.NameEN != "" && !latinSpelled(b.NameEN) {
		out = append(out, b.NameEN)
	}
	return out
}

func latinSpelled(s string) bool {
	return textnorm.SpellingScript(s) == "latin" && strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Latin, r) })
}

// sameNames: nothing that finds the entity changed.
func (b Brand) sameNames(o Brand) bool {
	norm := func(xs []string) []string {
		out := make([]string, len(xs))
		for i, x := range xs {
			out[i] = textnorm.Normalize(x)
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	return b.Type == o.Type && slices.Equal(norm(b.names()), norm(o.names()))
}

// ApplyBrand keeps a record, ties the brand to an entity and answers it.
// It returns the brand's state, or why the record was passed over
// (BrandRepeated, BrandOlder).
func (s *Store) ApplyBrand(ctx context.Context, b Brand) (string, error) {
	var outcome string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := lockRegistry(ctx, tx); err != nil {
			return err
		}
		held, err := brandHeld(ctx, tx, b.Ref)
		if err != nil {
			return err
		}
		if held != nil && held.Valid && !b.SentAt.After(held.SentAt) {
			outcome = BrandOlder
			if held.EventID == b.EventID {
				outcome = BrandRepeated
			}
			return nil
		}
		next, err := placeBrand(ctx, tx, held, b)
		if err != nil {
			return err
		}
		outcome = next.State
		return keepBrand(ctx, tx, held, next)
	})
	return outcome, err
}

// placeBrand decides which entity a brand is. A decision of our team
// stays: a link always, a refusal while the brand's names and type do.
func placeBrand(ctx context.Context, tx pgx.Tx, held *heldBrand, b Brand) (heldBrand, error) {
	next := heldBrand{Brand: b, Valid: true, State: BrandReview, By: byCode}
	linked := ""
	if held != nil && held.Valid {
		same := held.sameNames(b)
		if held.State == BrandLinked && (same || held.By == byTeam) || held.State == BrandRefused && same {
			next.State, next.Reason, next.EntityID, next.By = held.State, held.Reason, held.EntityID, held.By
			return next, nil
		}
		linked = held.EntityID
	}
	link := func(id string) (heldBrand, error) {
		next.State, next.EntityID = BrandLinked, id
		return next, nil
	}

	fits, err := brandFits(ctx, tx, b.names(), linked)
	if err != nil {
		return next, err
	}
	var sure []string // brands that have one of the names as their own
	other := false    // so has something that is no brand
	for _, f := range fits {
		switch {
		case !f.sure():
		case slices.Contains(brandEntityTypes, f.Type):
			sure = append(sure, f.EntityID)
		default:
			other = true
		}
	}
	switch {
	case linked != "" && (len(sure) == 0 && !other || slices.Contains(sure, linked)):
		// New names, and nothing says it is something else now.
		return link(linked)
	case len(sure) == 1 && !other:
		return link(sure[0])
	case len(fits) > 0:
		return next, nil
	}
	// Nothing has its name. A spelling that is an entity can be this brand
	// under another name, or a product of it: a person knows.
	if fits, err = brandFits(ctx, tx, b.spelled(), ""); err != nil || len(fits) > 0 {
		return next, err
	}
	id := brandSlug(b)
	var taken bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.entities WHERE entity_id = $1)`, id).Scan(&taken); err != nil {
		return next, err
	}
	if taken {
		return next, nil
	}
	if err := newBrandEntity(ctx, tx, id, b); err != nil {
		return next, err
	}
	return link(id)
}

// brandFit is an entity that has one of a brand's names or spellings.
type brandFit struct {
	EntityID, Name, Type string
	Generic              bool // only as a generic name
	Portal               bool // only as a spelling another brand of the portal brought
}

func (f brandFit) sure() bool { return !f.Generic && !f.Portal }

// brandFits finds the active entities that have one of names, as a
// reading's name finds its entity: as written, else without a leading
// clitic. Spellings that came from the portal for except don't count.
func brandFits(ctx context.Context, tx pgx.Tx, names []string, except string) ([]brandFit, error) {
	found := map[string]brandFit{}
	for _, name := range names {
		for _, key := range entities.NameKeys(name) {
			rows, err := tx.Query(ctx, `SELECT e.entity_id, e.name, e.type, a.ambiguous, a.source = 'portal'
				FROM analysis.entity_aliases a JOIN analysis.entities e USING (entity_id)
				WHERE a.alias_norm = $1 AND e.status = 'active' AND NOT (a.source = 'portal' AND a.entity_id = $2)`, key, except)
			if err != nil {
				return nil, err
			}
			fits, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (brandFit, error) {
				var f brandFit
				return f, r.Scan(&f.EntityID, &f.Name, &f.Type, &f.Generic, &f.Portal)
			})
			if err != nil {
				return nil, err
			}
			for _, f := range fits {
				if was, ok := found[f.EntityID]; !ok || f.sure() && !was.sure() {
					found[f.EntityID] = f
				}
			}
			if len(fits) > 0 {
				break
			}
		}
	}
	out := make([]brandFit, 0, len(found))
	for _, f := range found {
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b brandFit) int { return strings.Compare(a.EntityID, b.EntityID) })
	return out, nil
}

// letterFold writes the accented Latin letters names use (Kurdish, Turkish,
// French, Spanish) without their marks.
var letterFold = strings.NewReplacer("à", "a", "á", "a", "â", "a", "ä", "a", "ã", "a", "å", "a", "ç", "c", "č", "c", "è", "e", "é", "e", "ê", "e",
	"ë", "e", "ğ", "g", "ì", "i", "í", "i", "î", "i", "ï", "i", "ı", "i", "ñ", "n", "ò", "o", "ó", "o", "ô", "o", "ö", "o", "õ", "o", "ø", "o",
	"š", "s", "ş", "s", "ù", "u", "ú", "u", "û", "u", "ü", "u", "ý", "y", "ž", "z", "'", "", "’", "")

// brandSlug is a new entity's ID: its Latin name, or a random one.
func brandSlug(b Brand) string {
	name := b.latinName()
	words := strings.FieldsFunc(letterFold.Replace(strings.ToLower(name)), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	id := strings.Join(words, "-")
	if len(id) > 60 {
		id = strings.Trim(id[:60], "-")
	}
	if len(id) < 2 {
		id = "brand-" + uuid.NewString()[:8]
	}
	return id
}

func (b Brand) latinName() string {
	for _, n := range []string{b.NameEN, b.Name} {
		if latinSpelled(n) {
			return n
		}
	}
	return ""
}

func (b Brand) arabicName() string {
	for _, n := range []string{b.Name, b.NameEN} {
		if textnorm.SpellingScript(n) == "arabic" {
			return n
		}
	}
	return ""
}

// newBrandEntity makes a brand's entity. Its two names are the entity's
// own; one that is a generic name of others is generic here too. Names of
// it that readings found before, waiting for the entity review, are
// settled with it.
func newBrandEntity(ctx context.Context, tx pgx.Tx, id string, b Brand) error {
	arabic := b.arabicName()
	name := orDefault(b.latinName(), orDefault(arabic, b.Name))
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.entities (entity_id, name, name_ar, type, from_portal) VALUES ($1, $2, NULLIF($3,''), $4, true)`,
		id, name, arabic, b.Type); err != nil {
		return fmt.Errorf("new entity: %w", err)
	}
	var norms []string
	for _, n := range b.names() {
		norm := textnorm.Normalize(n)
		norms = append(norms, norm)
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.entity_aliases (alias_norm, entity_id, alias, source, ambiguous)
			SELECT $1, $2, $3, 'discovered', EXISTS (SELECT 1 FROM analysis.entity_aliases WHERE alias_norm = $1 AND ambiguous AND source <> 'portal')
			ON CONFLICT DO NOTHING`, norm, id, n); err != nil {
			return fmt.Errorf("new entity: %w", err)
		}
	}
	rows, err := tx.Query(ctx, `SELECT norm, type, surface FROM analysis.entity_candidates
		WHERE status = 'pending' AND norm = ANY($1) AND type = ANY($2) FOR UPDATE`, norms, brandEntityTypes)
	if err != nil {
		return err
	}
	cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (c Candidate, err error) {
		return c, r.Scan(&c.ContentID, &c.Type, &c.Surface) // ContentID: the candidate's norm
	})
	if err != nil {
		return err
	}
	for _, c := range cands {
		if err := linkCandidate(ctx, tx, c.Surface, id); err != nil {
			return err
		}
		if err := closeCandidate(ctx, tx, c.ContentID, c.Type, "merged", id, "portal"); err != nil {
			return err
		}
	}
	return nil
}

// keepBrand stores a decision, brings the entities it touches in line and
// answers.
func keepBrand(ctx context.Context, tx pgx.Tx, held *heldBrand, b heldBrand) error {
	var sent *time.Time
	if b.Valid {
		sent = &b.SentAt
	}
	if b.Spellings == nil {
		b.Spellings = []string{}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.tracked_brands (brand_ref, event_id, sent_at, type, name, name_en, spellings, state, reason,
			entity_id, decided_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10,''), $11)
		ON CONFLICT (brand_ref) DO UPDATE SET event_id = EXCLUDED.event_id, sent_at = EXCLUDED.sent_at, type = EXCLUDED.type,
			name = EXCLUDED.name, name_en = EXCLUDED.name_en, spellings = EXCLUDED.spellings, state = EXCLUDED.state,
			reason = EXCLUDED.reason, entity_id = EXCLUDED.entity_id, decided_by = EXCLUDED.decided_by, decided_at = now()`,
		b.Ref, b.EventID, sent, b.Type, b.Name, b.NameEN, b.Spellings, b.State, b.Reason, b.EntityID, b.By); err != nil {
		return fmt.Errorf("tracked brand: %w", err)
	}
	if held != nil && held.EntityID != "" && held.EntityID != b.EntityID {
		if err := leaveEntity(ctx, tx, held.EntityID); err != nil {
			return err
		}
	}
	if b.EntityID != "" {
		if err := syncBrandSpellings(ctx, tx, b.EntityID); err != nil {
			return err
		}
	}
	return answerBrand(ctx, tx, b.Ref)
}

// syncBrandSpellings makes the spellings an entity has only from the portal
// those of the brands that are it now. One it has otherwise stays as it is.
func syncBrandSpellings(ctx context.Context, tx pgx.Tx, entityID string) error {
	rows, err := tx.Query(ctx, `SELECT array[name, name_en] || spellings FROM analysis.tracked_brands WHERE entity_id = $1 ORDER BY brand_ref`, entityID)
	if err != nil {
		return err
	}
	lists, err := pgx.CollectRows(rows, pgx.RowTo[[]string])
	if err != nil {
		return err
	}
	norms, spelled := []string{}, []string{}
	for _, x := range slices.Concat(lists...) {
		if norm := textnorm.Normalize(x); norm != "" && !slices.Contains(norms, norm) {
			norms, spelled = append(norms, norm), append(spelled, x)
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM analysis.entity_aliases WHERE entity_id = $1 AND source = 'portal' AND alias_norm <> ALL($2)`,
		entityID, norms); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO analysis.entity_aliases (alias_norm, entity_id, alias, source)
		SELECT n, $1, a, 'portal' FROM unnest($2::text[], $3::text[]) AS x (n, a) ON CONFLICT DO NOTHING`, entityID, norms, spelled)
	return err
}

// leaveEntity is called when a brand is no longer an entity: the spellings
// known only from that brand go, and so does an entity made from the portal
// that nothing else names or uses.
func leaveEntity(ctx context.Context, tx pgx.Tx, entityID string) error {
	if err := syncBrandSpellings(ctx, tx, entityID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM analysis.entities e WHERE entity_id = $1 AND from_portal AND status = 'active'
		AND NOT EXISTS (SELECT 1 FROM analysis.tracked_brands WHERE entity_id = $1)
		AND NOT EXISTS (SELECT 1 FROM analysis.entity_mentions WHERE entity_id = $1)
		AND NOT EXISTS (SELECT 1 FROM analysis.rollup_entity_daily_left WHERE entity_id = $1)
		AND NOT EXISTS (SELECT 1 FROM analysis.entity_candidates WHERE resolved_entity_id = $1)
		AND NOT EXISTS (SELECT 1 FROM analysis.client_entities WHERE entity_id = $1)
		AND NOT EXISTS (SELECT 1 FROM analysis.entities WHERE merged_into = $1)
		AND NOT EXISTS (SELECT 1 FROM analysis.discovered_keywords WHERE entity_id = $1)
		AND NOT EXISTS (SELECT 1 FROM analysis.persons WHERE entity_id = $1)`, entityID)
	return err
}

// answerBrand queues a brand's answer as it stands now.
func answerBrand(ctx context.Context, tx pgx.Tx, ref string) error {
	var event, state, reason, entityID string
	var decided time.Time
	if err := tx.QueryRow(ctx, `SELECT event_id, state, reason, coalesce(entity_id, ''), decided_at FROM analysis.tracked_brands WHERE brand_ref = $1`,
		ref).Scan(&event, &state, &reason, &entityID, &decided); err != nil {
		return fmt.Errorf("tracked brand: %w", err)
	}
	msg := &analysisv1.TrackedBrandEntity{
		EventId:      uuid.NewString(),
		BrandRef:     ref,
		BrandEventId: event,
		DecidedAt:    timestamppb.New(decided),
		Provenance: &analysisv1.Provenance{Producer: Producer, ProducerVersion: ProducerVersion, AnalyzedAt: timestamppb.New(decided),
			Purpose: "current", AnalysisVersion: 1},
	}
	switch state {
	case BrandLinked:
		msg.State, msg.EntityId = analysisv1.TrackedBrandState_TRACKED_BRAND_STATE_LINKED, entityID
		var since time.Time
		if err := tx.QueryRow(ctx, `WITH RECURSIVE same AS (
				SELECT entity_id, created_at FROM analysis.entities WHERE entity_id = $1
				UNION SELECT e.entity_id, e.created_at FROM analysis.entities e JOIN same ON e.merged_into = same.entity_id)
			SELECT min(created_at), coalesce(array_agg(entity_id ORDER BY entity_id) FILTER (WHERE entity_id <> $1), '{}') FROM same`,
			entityID).Scan(&since, &msg.FormerEntityIds); err != nil {
			return fmt.Errorf("tracked brand: %w", err)
		}
		if since.After(decided) {
			since = decided
		}
		msg.KnownSince = timestamppb.New(since)
	case BrandRefused:
		msg.State, msg.Reason = analysisv1.TrackedBrandState_TRACKED_BRAND_STATE_REFUSED, brandRefusals[reason]
	default:
		msg.State = analysisv1.TrackedBrandState_TRACKED_BRAND_STATE_UNDER_REVIEW
	}
	if err := dropUnsentAnswers(ctx, tx, ref); err != nil {
		return err
	}
	return outbox(ctx, tx, topics.AnalysisTrackedBrandEntities, ref, msg)
}

// dropUnsentAnswers takes a brand's answers that haven't gone out: only the
// newest holds, and one held up (the topic refused it) must not go out
// after it, least of all after a tombstone. One being sent right now is
// waited for.
func dropUnsentAnswers(ctx context.Context, tx pgx.Tx, ref string) error {
	_, err := tx.Exec(ctx, `DELETE FROM analysis.outbox WHERE topic = $1 AND key = $2`, topics.AnalysisTrackedBrandEntities, ref)
	return err
}

// RefuseBrandRecord answers a record that fails the contract but names its
// brand and event: refused as invalid, unless a good one is held, which
// stays. Nothing else of the record is kept.
func (s *Store) RefuseBrandRecord(ctx context.Context, ref, eventID string) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := lockRegistry(ctx, tx); err != nil {
			return err
		}
		held, err := brandHeld(ctx, tx, ref)
		if err != nil || held != nil && (held.Valid || held.EventID == eventID) {
			return err
		}
		return keepBrand(ctx, tx, held, heldBrand{Brand: Brand{Ref: ref, EventID: eventID}, State: BrandRefused, Reason: reasonInvalid, By: byCode})
	})
}

// ForgetBrand ends a brand nobody follows any more: its row, the spellings
// known only from it, its answer (a tombstone), and an entity made for it
// that nothing else names. It is safe to repeat.
func (s *Store) ForgetBrand(ctx context.Context, ref string) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := lockRegistry(ctx, tx); err != nil {
			return err
		}
		held, err := brandHeld(ctx, tx, ref)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM analysis.tracked_brands WHERE brand_ref = $1`, ref); err != nil {
			return err
		}
		if held != nil && held.EntityID != "" {
			if err := leaveEntity(ctx, tx, held.EntityID); err != nil {
				return err
			}
		}
		if err := dropUnsentAnswers(ctx, tx, ref); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO analysis.outbox (topic, key, type, payload) VALUES ($1, $2, $3, NULL)`,
			topics.AnalysisTrackedBrandEntities, ref, trackedBrandEntityType)
		return err
	})
}

// BrandChoice is our team's decision about a brand: one of an existing
// entity, a new one, or no brand at all.
type BrandChoice struct {
	EntityID string
	New      bool
	Refuse   bool
}

// DecideBrand applies our team's decision and answers the brand again. It
// returns the brand's state.
func (s *Store) DecideBrand(ctx context.Context, ref string, c BrandChoice) (string, error) {
	var state string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := lockRegistry(ctx, tx); err != nil {
			return err
		}
		held, err := brandHeld(ctx, tx, ref)
		if err != nil {
			return err
		}
		if held == nil || !held.Valid {
			return errors.New("no valid record of that brand is held")
		}
		next := heldBrand{Brand: held.Brand, Valid: true, State: BrandLinked, EntityID: c.EntityID, By: byTeam}
		switch {
		case c.Refuse:
			next.State, next.Reason, next.EntityID = BrandRefused, reasonNotABrand, ""
		case c.New:
			if next.EntityID, err = freeEntityID(ctx, tx, brandSlug(held.Brand)); err != nil {
				return err
			}
			if err := newBrandEntity(ctx, tx, next.EntityID, held.Brand); err != nil {
				return err
			}
		default:
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.entities WHERE entity_id = $1 AND status = 'active' AND type = ANY($2))`,
				c.EntityID, brandEntityTypes).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return errors.New("no active brand, product, organization or media outlet has that entity ID")
			}
		}
		state = next.State
		return keepBrand(ctx, tx, held, next)
	})
	return state, err
}

// moveBrands follows a merge: the brands of from are into, all of into's
// are answered again (an ID more is a former one), and those under review
// are looked at again, as two entities that fitted can be one now.
func moveBrands(ctx context.Context, tx pgx.Tx, from, into string) error {
	if _, err := tx.Exec(ctx, `UPDATE analysis.tracked_brands SET entity_id = $2 WHERE entity_id = $1`, from, into); err != nil {
		return err
	}
	if err := answerBrandsOf(ctx, tx, into); err != nil {
		return err
	}
	return reviewBrands(ctx, tx)
}

// answerBrandsOf answers an entity's brands again.
func answerBrandsOf(ctx context.Context, tx pgx.Tx, into string) error {
	rows, err := tx.Query(ctx, `UPDATE analysis.tracked_brands SET decided_at = now() WHERE entity_id = $1 RETURNING brand_ref`, into)
	if err != nil {
		return err
	}
	refs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if len(refs) > 0 {
		if err := syncBrandSpellings(ctx, tx, into); err != nil {
			return err
		}
	}
	for _, ref := range refs {
		if err := answerBrand(ctx, tx, ref); err != nil {
			return err
		}
	}
	return nil
}

// reviewBrands looks at the brands under review again.
func reviewBrands(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `SELECT brand_ref FROM analysis.tracked_brands WHERE state = 'under_review' ORDER BY brand_ref`)
	if err != nil {
		return err
	}
	refs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, ref := range refs {
		held, err := brandHeld(ctx, tx, ref)
		if err != nil {
			return err
		}
		next, err := placeBrand(ctx, tx, held, held.Brand)
		if err != nil {
			return err
		}
		if next.State != BrandReview {
			if err := keepBrand(ctx, tx, held, next); err != nil {
				return err
			}
		}
	}
	return nil
}

// BrandStates counts the brands held by state.
func (s *Store) BrandStates(ctx context.Context) (map[string]int, error) {
	rows, err := s.DB.Query(ctx, `SELECT state, count(*)::int FROM analysis.tracked_brands GROUP BY state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return nil, err
		}
		out[state] = n
	}
	return out, rows.Err()
}

// BrandRow is one brand for our team. Its names and what fits them are for
// a person's screen only.
type BrandRow struct {
	Ref, State, Reason, By string
	DecidedAt              time.Time
	EntityID               string
	Brand                  Brand
	Fits                   []BrandFit
}

// BrandFit is an entity that has one of a brand's names or spellings.
type BrandFit struct {
	EntityID, Name, Type string
	// How: name, generic name, another brand's spelling, or spelling (one
	// of the brand's other spellings).
	How string
}

// Brands lists the brands held in a state ("" = all), those decided last
// first. With fits, each one under review comes with the entities it could
// be.
func (s *Store) Brands(ctx context.Context, state string, fits bool) ([]BrandRow, error) {
	var out []BrandRow
	err := pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT brand_ref, state, reason, decided_by, decided_at, coalesce(entity_id, ''), type, name, name_en, spellings
			FROM analysis.tracked_brands WHERE $1 = '' OR state = $1 ORDER BY decided_at DESC, brand_ref`, state)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (b BrandRow, err error) {
			return b, r.Scan(&b.Ref, &b.State, &b.Reason, &b.By, &b.DecidedAt, &b.EntityID, &b.Brand.Type, &b.Brand.Name, &b.Brand.NameEN,
				&b.Brand.Spellings)
		})
		if err != nil || !fits {
			return err
		}
		for i := range out {
			if out[i].State != BrandReview {
				continue
			}
			byName, err := brandFits(ctx, tx, out[i].Brand.names(), "")
			if err != nil {
				return err
			}
			for _, f := range byName {
				how := "name"
				switch {
				case f.Generic:
					how = "generic name"
				case f.Portal:
					how = "another brand's spelling"
				}
				out[i].Fits = append(out[i].Fits, BrandFit{EntityID: f.EntityID, Name: f.Name, Type: f.Type, How: how})
			}
			spelled, err := brandFits(ctx, tx, out[i].Brand.spelled(), "")
			if err != nil {
				return err
			}
			for _, f := range spelled {
				if !slices.ContainsFunc(byName, func(x brandFit) bool { return x.EntityID == f.EntityID }) {
					out[i].Fits = append(out[i].Fits, BrandFit{EntityID: f.EntityID, Name: f.Name, Type: f.Type, How: "spelling"})
				}
			}
		}
		return nil
	})
	return out, err
}

// UnnamedPortalEntities are the entities made from the portal's brands that
// no reading names yet: they are shown to no model.
func (s *Store) UnnamedPortalEntities(ctx context.Context) (map[string]bool, error) {
	rows, err := s.DB.Query(ctx, `SELECT entity_id FROM analysis.entities e WHERE from_portal
		AND NOT EXISTS (SELECT 1 FROM analysis.entity_mentions m WHERE m.entity_id = e.entity_id)
		AND NOT EXISTS (SELECT 1 FROM analysis.rollup_entity_daily_left l WHERE l.entity_id = e.entity_id)`)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}
