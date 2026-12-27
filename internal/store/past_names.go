package store

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// pastMentions are the entities the past readings name.
const pastMentions = `(SELECT p.analyzed_at, e->>'id' AS id, e->>'name' AS name, e->>'type' AS type
	FROM analysis.past_readings p CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(p.result->'entities') = 'array'
		THEN p.result->'entities' ELSE '[]' END) e)`

// PastEntities are the entities the past readings carry the IDs of, with the
// registry's names for them then (a reading keeps no other name of what it
// linked: see ReadTwice) and how surely each name meant them.
func (s *Store) PastEntities(ctx context.Context) ([]entities.PastEntity, error) {
	type key struct{ id, norm string }
	type spelling struct {
		texts  map[string]int
		linked int
		first  time.Time
	}
	names := map[key]*spelling{}
	types := map[string]map[string]int{}
	ents := map[string]*entities.PastEntity{}
	var out []entities.PastEntity
	err := pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, name, coalesce(type, ''), count(*)::int, min(analyzed_at) FROM `+pastMentions+` m
			WHERE id <> '' AND name <> '' GROUP BY 1, 2, 3`)
		if err != nil {
			return err
		}
		var id, name, typ string
		var n int
		var first time.Time
		if _, err := pgx.ForEachRow(rows, []any{&id, &name, &typ, &n, &first}, func() error {
			e := ents[id]
			if e == nil {
				e = &entities.PastEntity{ID: id, First: first}
				ents[id], types[id] = e, map[string]int{}
			}
			e.Mentions += n
			types[id][typ] += n
			if first.Before(e.First) {
				e.First = first
			}
			k := key{id, textnorm.Normalize(name)}
			if k.norm == "" {
				return nil
			}
			sp := names[k]
			if sp == nil {
				sp = &spelling{texts: map[string]int{}, first: first}
				names[k] = sp
			}
			sp.texts[name] += n
			sp.linked += n
			if first.Before(sp.first) {
				sp.first = first
			}
			return nil
		}); err != nil {
			return err
		}
		// Of all the times each of them was named since it first meant the
		// entity: also as another one, or as none.
		if _, err := tx.Exec(ctx, `CREATE TEMP TABLE past_names (name text NOT NULL, n int NOT NULL, first timestamptz NOT NULL) ON COMMIT DROP`); err != nil {
			return err
		}
		keys := make([]key, 0, len(names))
		var in [][]any
		for k, sp := range names {
			keys = append(keys, k)
			for text := range sp.texts {
				in = append(in, []any{text, len(keys) - 1, sp.first})
			}
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"past_names"}, []string{"name", "n", "first"}, pgx.CopyFromRows(in)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `ANALYZE past_names`); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT t.n, count(*)::int FROM past_names t JOIN `+pastMentions+` m ON m.name = t.name AND m.analyzed_at >= t.first GROUP BY 1`)
		if err != nil {
			return err
		}
		all := make([]int, len(keys))
		var i int
		if _, err := pgx.ForEachRow(rows, []any{&i, &n}, func() error {
			all[i] = n
			return nil
		}); err != nil {
			return err
		}
		for i, k := range keys {
			sp := names[k]
			ents[k.id].Spellings = append(ents[k.id].Spellings, entities.PastSpelling{Text: most(sp.texts), Linked: sp.linked, All: all[i]})
		}
		for id, e := range ents {
			e.Type = most(types[id])
			out = append(out, *e)
		}
		return nil
	})
	return out, err
}

// ReadTwice are the texts that have a past reading and one of this database's
// own, unchanged between the two, and what each of them names.
func (s *Store) ReadTwice(ctx context.Context) ([]entities.Twice, error) {
	rows, err := s.DB.Query(ctx, `SELECT p.analyzed_at, coalesce(c.text, ''), coalesce(p.result->'entities', '[]'), coalesce((
			SELECT jsonb_agg(jsonb_build_object('id', coalesce(m.entity_id, ''), 'name', m.name, 'type', m.entity_type))
			FROM analysis.entity_mentions m WHERE m.created_at = a.created_at AND m.content_id = a.content_id AND m.version = a.version), '[]')
		FROM analysis.past_readings p
		JOIN analysis.content_index i ON i.content_id = p.content_id AND i.analyzed_hash = p.input_hash
		JOIN analysis.analyses a ON a.created_at = i.created_at AND a.content_id = i.content_id AND a.is_current AND a.taken_from IS NULL AND NOT a.refused
		JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id`)
	if err != nil {
		return nil, err
	}
	var out []entities.Twice
	var at time.Time
	var text string
	var past, now []entities.Named
	_, err = pgx.ForEachRow(rows, []any{&at, &text, &past, &now}, func() error {
		out = append(out, entities.Twice{At: at, Text: text, Past: past, Now: now})
		past, now = nil, nil
		return nil
	})
	return out, err
}

// most is the key counted most, the first of them by name.
func most(counts map[string]int) string {
	best := ""
	for k, n := range counts {
		if m := counts[best]; best == "" || n > m || n == m && k < best {
			best = k
		}
	}
	return best
}

// PastSince is what was decided on names since this database began. An
// entity keeps its ID when a person decided it, or it is on a list of the
// owner's or of our own, or the portal or a client follows it, or a person
// on the team page is it, or another was merged into it.
func (s *Store) PastSince(ctx context.Context) (since entities.PastSince, err error) {
	rows, err := s.DB.Query(ctx, `SELECT norm, type FROM analysis.entity_candidates WHERE status = 'rejected'`)
	if err != nil {
		return since, err
	}
	refused := map[[2]string]bool{}
	var norm, typ string
	if _, err := pgx.ForEachRow(rows, []any{&norm, &typ}, func() error {
		refused[[2]string{norm, typ}] = true
		return nil
	}); err != nil {
		return since, err
	}
	rows, err = s.DB.Query(ctx, `SELECT entity_id FROM analysis.entities WHERE from_portal
		UNION SELECT entity_id FROM analysis.entity_aliases WHERE source NOT IN ('discovered', 'archive')
		UNION SELECT resolved_entity_id FROM analysis.entity_candidates WHERE resolved_by = 'owner' AND resolved_entity_id IS NOT NULL
		UNION SELECT entity_id FROM analysis.tracked_brands WHERE entity_id IS NOT NULL
		UNION SELECT entity_id FROM analysis.client_entities
		UNION SELECT entity_id FROM analysis.persons WHERE entity_id IS NOT NULL
		UNION SELECT defined_entity FROM analysis.persons WHERE defined_entity IS NOT NULL
		UNION SELECT merged_into FROM analysis.entities WHERE merged_into IS NOT NULL`)
	if err != nil {
		return since, err
	}
	keep := map[string]bool{}
	var id string
	if _, err := pgx.ForEachRow(rows, []any{&id}, func() error {
		keep[id] = true
		return nil
	}); err != nil {
		return since, err
	}
	rows, err = s.DB.Query(ctx, `SELECT entity_id, sum(n)::int FROM (
			SELECT entity_id, count(*) AS n FROM analysis.entity_mentions WHERE entity_id IS NOT NULL GROUP BY 1
			UNION ALL SELECT entity_id, mentions FROM analysis.rollup_entity_daily_left) x GROUP BY 1`)
	if err != nil {
		return since, err
	}
	named := map[string]int{}
	var n int
	if _, err := pgx.ForEachRow(rows, []any{&id, &n}, func() error {
		named[id] = n
		return nil
	}); err != nil {
		return since, err
	}
	rows, err = s.DB.Query(ctx, `SELECT entity_id, created_at FROM analysis.entities WHERE status = 'active'`)
	if err != nil {
		return since, err
	}
	made := map[string]time.Time{}
	var at time.Time
	if _, err := pgx.ForEachRow(rows, []any{&id, &at}, func() error {
		made[id] = at
		return nil
	}); err != nil {
		return since, err
	}
	return entities.PastSince{Refused: func(norm, typ string) bool { return refused[[2]string{norm, typ}] },
		Keep: func(id string) bool { return keep[id] }, Named: func(id string) int { return named[id] },
		Made: func(id string) time.Time { return made[id] }}, nil
}

// Refusal is who refused a name, and when.
type Refusal struct {
	By string
	At time.Time
}

// Refusals are the refused names, by norm and type.
func (s *Store) Refusals(ctx context.Context) (map[[2]string]Refusal, error) {
	rows, err := s.DB.Query(ctx, `SELECT norm, type, coalesce(resolved_by, ''), coalesce(resolved_at, last_seen) FROM analysis.entity_candidates WHERE status = 'rejected'`)
	if err != nil {
		return nil, err
	}
	out := map[[2]string]Refusal{}
	var norm, typ string
	var r Refusal
	_, err = pgx.ForEachRow(rows, []any{&norm, &typ, &r.By, &r.At}, func() error {
		out[[2]string{norm, typ}] = r
		return nil
	})
	return out, err
}

// NamedSince counts, for each step of a plan, how often this database's own
// readings name its entity: those linked to it today, and those of its sure
// names that carry no ID yet (of a refused one, its names of then).
func (s *Store) NamedSince(ctx context.Context, since entities.PastSince, steps []entities.PastStep) ([]int, error) {
	counted := map[string]bool{}
	out := make([]int, len(steps))
	var names []string
	var of []int32
	for i, st := range steps {
		// Several past IDs can be one entity today: it counts once.
		for _, id := range []string{st.Into, st.From} {
			if !counted[id] {
				out[i], counted[id] = out[i]+since.Named(id), true
			}
		}
		own := append(slices.Clone(st.Sure), st.Name, st.NameAR)
		switch st.Fate {
		case entities.PastPrivate:
			continue
		case entities.PastRefused, entities.PastUndone:
			own = st.Past.Names()
		}
		for _, name := range own {
			if name != "" {
				names, of = append(names, name), append(of, int32(i))
			}
		}
	}
	rows, err := s.DB.Query(ctx, `SELECT t.i, count(*)::int FROM (SELECT DISTINCT i, analysis.ar_normalize(lower(name)) AS norm FROM unnest($1::text[], $2::int[]) AS t(name, i)) t
		JOIN analysis.entity_mentions m ON m.entity_id IS NULL AND analysis.ar_normalize(lower(m.name)) = t.norm GROUP BY 1`, names, of)
	if err != nil {
		return nil, err
	}
	var i int32
	var n int
	_, err = pgx.ForEachRow(rows, []any{&i, &n}, func() error {
		out[i] += n
		return nil
	})
	return out, err
}

// RestoreEntities carries out the steps of a plan (entities.PlanPast), some
// at a time: past entities come back with their IDs or become former ones of
// today's, their spellings are added (source "archive"), and what this
// database's readings named without an ID until now is linked to them, as
// when a candidate is decided. A step done already changes nothing. It
// returns how many mentions were linked.
func (s *Store) RestoreEntities(ctx context.Context, steps []entities.PastStep) (int, error) {
	linked := 0
	for part := range slices.Chunk(steps, 50) {
		var l pastLinks
		err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			l = pastLinks{}
			if err := lockRegistry(ctx, tx); err != nil {
				return err
			}
			for _, st := range part {
				if err := restoreEntity(ctx, tx, st, &l); err != nil {
					return fmt.Errorf("an entity of the past: %w", err)
				}
			}
			// The items' topics once for all of them: by one entity at a time
			// the whole table of readings would be read for each.
			_, err := tx.Exec(ctx, `UPDATE analysis.analyses a SET topics = analysis.topics_replace(coalesce(a.topics, '{}') || m.tags, NULL, NULL)
				FROM (SELECT at, id, array_agg(DISTINCT '@' || entity) AS tags FROM unnest($1::timestamptz[], $2::text[], $3::text[]) AS v(at, id, entity)
					WHERE id NOT LIKE 'media:%' GROUP BY 1, 2) m
				WHERE a.created_at = m.at AND a.content_id = m.id AND a.is_current AND NOT coalesce(a.topics, '{}') @> m.tags`, l.at, l.items, l.ids)
			return err
		})
		if err != nil {
			return linked, err
		}
		linked += len(l.items)
	}
	return linked, pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := lockRegistry(ctx, tx); err != nil {
			return err
		}
		return reviewBrands(ctx, tx)
	})
}

// pastLinks are the mentions linked: of which item, to which entity.
type pastLinks struct {
	at         []time.Time
	items, ids []string
}

func restoreEntity(ctx context.Context, tx pgx.Tx, st entities.PastStep, l *pastLinks) error {
	p := st.Past
	sure := st.Sure
	switch st.Fate {
	case entities.PastPrivate:
		return nil
	case entities.PastRefused, entities.PastUndone:
		if st.Fate == entities.PastUndone {
			if err := undoRestored(ctx, tx, p); err != nil {
				return err
			}
		}
		if p.Type != "person_public" {
			return nil
		}
		// A person stays refused under the registry's name of then too: the
		// readings taken over name them by it.
		for _, name := range p.Names() {
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.entity_candidates (norm, type, surface, seen, status, resolved_by, resolved_at)
				VALUES ($1, $2, $3, 0, 'rejected', 'archive', now())
				ON CONFLICT (norm, type) DO UPDATE SET status = 'rejected', resolved_by = 'archive', resolved_at = now()
				WHERE entity_candidates.status = 'pending'`, textnorm.Normalize(name), p.Type, name); err != nil {
				return err
			}
		}
		return nil
	case entities.PastNew:
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.entities (entity_id, name, name_ar, type, public_figure, created_at)
			VALUES ($1, $2, NULLIF($3, ''), $4, $5, $6) ON CONFLICT (entity_id) DO UPDATE
				SET status = 'active', name = EXCLUDED.name, name_ar = EXCLUDED.name_ar, updated_at = now() WHERE $7 AND entities.status = 'rejected'`,
			p.ID, st.Name, st.NameAR, p.Type, p.Type == "person_public", p.First, st.Accepted)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// Made meanwhile, or put aside by hand: that stands.
			return nil
		}
		sure = append(slices.Clone(sure), st.Name)
		if st.NameAR != "" {
			sure = append(sure, st.NameAR)
		}
	case entities.PastFormer:
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.entities (entity_id, name, name_ar, type, public_figure, status, merged_into, created_at)
			SELECT $1, name, name_ar, type, public_figure, 'merged', entity_id, $3 FROM analysis.entities WHERE entity_id = $2 AND status = 'active'
			ON CONFLICT DO NOTHING`, p.ID, st.Into, p.First)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
	case entities.PastBack:
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.entities (entity_id, name, name_ar, type, public_figure, created_at)
			SELECT $1, name, name_ar, type, public_figure, $3 FROM analysis.entities WHERE entity_id = $2 AND status = 'active'
			ON CONFLICT DO NOTHING`, p.ID, st.From, p.First)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		if err := mergeEntity(ctx, tx, st.From, p.ID); err != nil {
			return err
		}
	}
	for i, names := range [][]string{sure, st.Hints} {
		for _, name := range names {
			// The plan is a moment old: a name that went to another entity
			// since stays with it.
			norm := textnorm.Normalize(name)
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.entity_aliases (alias_norm, entity_id, alias, source, ambiguous)
				SELECT $1, $2, $3, 'archive', $4 WHERE EXISTS (SELECT 1 FROM analysis.entities WHERE entity_id = $2 AND status = 'active')
					AND NOT EXISTS (SELECT 1 FROM analysis.entity_aliases WHERE alias_norm = $1 AND entity_id <> $2)
				ON CONFLICT DO NOTHING`, norm, st.Into, name, i == 1); err != nil {
				return err
			}
		}
	}
	if st.Fate == entities.PastFormer {
		// One more former ID: the portal's brands of it are answered again.
		if err := answerBrandsOf(ctx, tx, st.Into); err != nil {
			return err
		}
	}
	if st.Accepted {
		// A person's decision takes the place of the refusal of its own
		// names, and keeps it from now on (PastSince).
		var norms []string
		for _, name := range p.Names() {
			norms = append(norms, textnorm.Normalize(name))
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.entity_candidates (norm, type, surface, seen, status, resolved_entity_id, resolved_by, resolved_at)
			SELECT norm, $3, surface, 0, $5, $4, 'owner', now() FROM unnest($1::text[], $2::text[]) AS t(norm, surface)
			ON CONFLICT (norm, type) DO UPDATE SET status = EXCLUDED.status, resolved_entity_id = EXCLUDED.resolved_entity_id, resolved_by = 'owner', resolved_at = now()
			WHERE entity_candidates.status IN ('pending', 'rejected')`,
			norms, p.Names(), p.Type, st.Into, map[bool]string{true: "accepted", false: "merged"}[st.Into == p.ID]); err != nil {
			return err
		}
	}
	if len(sure) == 0 {
		return nil
	}
	// Candidates of its names are decided by this, and earlier mentions of
	// them linked.
	norms := make([]string, len(sure))
	for i, name := range sure {
		norms[i] = textnorm.Normalize(name)
	}
	if _, err := tx.Exec(ctx, `UPDATE analysis.entity_candidates c SET status = CASE WHEN $3 THEN 'accepted' ELSE 'merged' END, resolved_entity_id = $2,
			resolved_by = 'archive', resolved_at = now()
		FROM analysis.entity_aliases a WHERE c.norm = ANY($1) AND c.status = 'pending' AND a.alias_norm = c.norm AND a.entity_id = $2 AND NOT a.ambiguous`,
		norms, st.Into, st.Fate == entities.PastNew); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `WITH linked AS (
			UPDATE analysis.entity_mentions SET entity_id = $1 WHERE entity_id IS NULL AND analysis.ar_normalize(lower(name)) = ANY(ARRAY(
				SELECT analysis.ar_normalize(lower(a.alias)) FROM analysis.entity_aliases a WHERE a.alias_norm = ANY($2) AND a.entity_id = $1 AND NOT a.ambiguous))
			RETURNING created_at, content_id, day),
		dirty AS (
			INSERT INTO analysis.rollup_dirty (day) SELECT DISTINCT day FROM linked ON CONFLICT (day) DO UPDATE SET marked_at = now())
		SELECT created_at, content_id FROM linked`, st.Into, norms)
	if err != nil {
		return err
	}
	var at time.Time
	var item string
	_, err = pgx.ForEachRow(rows, []any{&at, &item}, func() error {
		l.at, l.items, l.ids = append(l.at, at), append(l.items, item), append(l.ids, st.Into)
		return nil
	})
	return err
}

// undoRestored takes an entity that came back off the list again: its row
// stays, as rejected, and what this database's readings linked to it since
// loses the ID. Nothing changes when somebody decided on it meanwhile.
func undoRestored(ctx context.Context, tx pgx.Tx, p entities.PastEntity) error {
	tag, err := tx.Exec(ctx, `UPDATE analysis.entities SET status = 'rejected', updated_at = now()
		WHERE entity_id = $1 AND status = 'active' AND created_at = $2 AND NOT from_portal
			AND NOT EXISTS (SELECT 1 FROM analysis.client_entities WHERE entity_id = $1)
			AND NOT EXISTS (SELECT 1 FROM analysis.persons WHERE $1 IN (entity_id, defined_entity))
			AND NOT EXISTS (SELECT 1 FROM analysis.tracked_brands WHERE entity_id = $1)`, p.ID, p.First)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	for _, sql := range []string{
		`INSERT INTO analysis.rollup_dirty (day) SELECT DISTINCT day FROM analysis.entity_mentions WHERE entity_id = $1
			ON CONFLICT (day) DO UPDATE SET marked_at = now()`,
		`UPDATE analysis.entity_mentions SET entity_id = NULL WHERE entity_id = $1`,
		`UPDATE analysis.analyses SET topics = analysis.topics_replace(topics, '@' || $1, NULL) WHERE topics @> ARRAY['@' || $1]`,
		`UPDATE analysis.entity_mentions SET topics = analysis.topics_replace(topics, '@' || $1, NULL) WHERE topics @> ARRAY['@' || $1]`,
		// Its spellings would keep others from them, and names that were
		// decided by it wait for the curation again.
		`DELETE FROM analysis.entity_aliases WHERE entity_id = $1`,
		`UPDATE analysis.entity_candidates SET status = 'pending', resolved_entity_id = NULL, resolved_by = NULL, resolved_at = NULL
			WHERE resolved_entity_id = $1`,
	} {
		if _, err := tx.Exec(ctx, sql, p.ID); err != nil {
			return err
		}
	}
	return moveEntityLeft(ctx, tx, p.ID, nil)
}
