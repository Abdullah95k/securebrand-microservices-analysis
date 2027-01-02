package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// The keyword list that grows (REQ-027, migration 00020): the daily
// counts, the candidates, and what the CLI shows. Counts and public terms
// only; no item text is written.

// lockDiscover keeps two replicas from writing the same day.
const lockDiscover = 4200110

// GroupKeyword is one of the owner's listed keywords or one of its current
// variants, with its group.
type GroupKeyword struct {
	ID, Group, Spelling string
	Variant, Ambiguous  bool
}

// DiscoveryKeywords returns the listed keywords and their current
// variants, with their groups. A variant the collectors were told is an
// everyday word is ambiguous here too.
func (s *Store) DiscoveryKeywords(ctx context.Context) ([]GroupKeyword, error) {
	rows, err := s.DB.Query(ctx, `SELECT keyword_id, grp, keyword, false, false FROM analysis.keywords WHERE listed
		UNION ALL
		SELECT v.keyword_id, k.grp, v.spelling, true, v.ambiguous OR v.everyday_out FROM analysis.keyword_variants v
		JOIN analysis.keywords k ON k.keyword_id = v.keyword_id WHERE k.listed AND v.last_version = k.version
		ORDER BY 1, 4, 3`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (GroupKeyword, error) {
		var k GroupKeyword
		err := r.Scan(&k.ID, &k.Group, &k.Spelling, &k.Variant, &k.Ambiguous)
		return k, err
	})
}

// RecentEntities returns the entities approved from the review queue
// since a time (active, never a private person), with their aliases, those
// known only from the portal's brands left out.
func (s *Store) RecentEntities(ctx context.Context, since time.Time) ([]entities.Entity, []entities.Alias, error) {
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT e.entity_id, e.name, coalesce(e.name_ar, ''), e.type, e.public_figure
		FROM analysis.entity_candidates c JOIN analysis.entities e ON e.entity_id = c.resolved_entity_id
		WHERE c.status = 'accepted' AND c.resolved_at >= $1 AND e.status = 'active' AND e.type <> 'person_private'
		ORDER BY 1`, since)
	if err != nil {
		return nil, nil, err
	}
	ents, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (entities.Entity, error) {
		var e entities.Entity
		err := r.Scan(&e.ID, &e.Name, &e.NameAR, &e.Type, &e.PublicFigure)
		return e, err
	})
	if err != nil || len(ents) == 0 {
		return nil, nil, err
	}
	ids := make([]string, len(ents))
	for i, e := range ents {
		ids[i] = e.ID
	}
	arows, err := s.DB.Query(ctx, `SELECT alias, entity_id, ambiguous FROM analysis.entity_aliases WHERE entity_id = ANY($1) AND source <> 'portal' ORDER BY 2, 1`, ids)
	if err != nil {
		return nil, nil, err
	}
	aliases, err := pgx.CollectRows(arows, func(r pgx.CollectableRow) (entities.Alias, error) {
		var a entities.Alias
		err := r.Scan(&a.Alias, &a.EntityID, &a.Ambiguous)
		return a, err
	})
	return ents, aliases, err
}

// DiscoveryCounted returns the days already counted between two days
// (inclusive), as dates at midnight UTC.
func (s *Store) DiscoveryCounted(ctx context.Context, from, to time.Time) (map[time.Time]bool, error) {
	rows, err := s.DB.Query(ctx, `SELECT day FROM analysis.keyword_discovery_days WHERE day BETWEEN $1 AND $2`, Date(from), Date(to))
	if err != nil {
		return nil, err
	}
	days, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	out := map[time.Time]bool{}
	for _, d := range days {
		out[Date(d)] = true
	}
	return out, err
}

// Date is a day's date at midnight UTC (how a date column is passed).
func Date(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// DayBounds returns an Iraq-time day's start and end.
func (s *Store) DayBounds(day time.Time) (time.Time, time.Time) {
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, s.Loc)
	return start, start.AddDate(0, 0, 1)
}

// DiscoveryItem is one stored item as the count reads it; Author is the
// person it counts for (personKey), nil when not known.
type DiscoveryItem struct {
	Text      string
	Hashtags  []string
	Remove    []textnorm.Span
	Author    []byte
	Source    string
	Mentioned []string
}

// ScanDiscoveryItems calls fn for every visible item created in [from,
// to): posts and comments stored, and comments held unread (D-093). An
// item's Mentioned lists the groups among groups whose entity its current
// analysis mentions (none looked up when groups is empty).
func (s *Store) ScanDiscoveryItems(ctx context.Context, from, to time.Time, groups []string, fn func(DiscoveryItem) error) error {
	return s.scanDiscovery(ctx, from, to, groups, true, fn)
}

func (s *Store) scanDiscovery(ctx context.Context, from, to time.Time, groups []string, held bool, fn func(DiscoveryItem) error) error {
	rows, err := s.DB.Query(ctx, `SELECT coalesce(c.text, ''), coalesce(c.hashtags, '{}'), coalesce(c.tag_spans, '{}'), `+personKey+`, c.source_id,
			coalesce(CASE WHEN cardinality($3::text[]) > 0 THEN (SELECT array_agg(DISTINCT m.entity_id ORDER BY m.entity_id) FROM analysis.entity_mentions m
				JOIN analysis.analyses a ON a.created_at = m.created_at AND a.content_id = m.content_id AND a.version = m.version AND a.is_current
				WHERE m.created_at = c.created_at AND m.content_id = c.content_id AND m.entity_id = ANY($3)) END, '{}'), NULL::jsonb
		FROM analysis.content_items c `+personJoin+`
		WHERE c.created_at >= $1 AND c.created_at < $2 AND c.status = 'visible'
		UNION ALL
		SELECT coalesce(h.item->>'Text', ''),
			CASE WHEN jsonb_typeof(h.item->'Hashtags') = 'array' THEN ARRAY(SELECT jsonb_array_elements_text(h.item->'Hashtags')) ELSE '{}' END,
			'{}', `+heldPersonKey+`, h.source_id, '{}', h.item->'RemoveSpans'
		FROM analysis.comment_holds h
		WHERE $4 AND h.created_at >= $1 AND h.created_at < $2 AND h.status = 'visible' AND h.read_at IS NULL`, from, to, groups, held)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var it DiscoveryItem
		var spans []int32
		var held []byte
		if err := rows.Scan(&it.Text, &it.Hashtags, &spans, &it.Author, &it.Source, &it.Mentioned, &held); err != nil {
			return err
		}
		it.Remove = textnorm.IntsToSpans(spans)
		if len(held) > 0 && string(held) != "null" {
			// A bad span list only loses its spans (they are left in).
			_ = json.Unmarshal(held, &it.Remove)
		}
		if err := fn(it); err != nil {
			return err
		}
	}
	return rows.Err()
}

// DiscoveryTerm is one term kept for a group on a day.
type DiscoveryTerm struct {
	Group, Kind, Term string
	Items             int
	Authors, Sources  int
	Spelling, Entity  string
}

// DiscoveryDay is one counted day.
type DiscoveryDay struct {
	Day            time.Time
	Items, Matched int
	Groups         map[string]int
	Terms          []DiscoveryTerm
	// Background: items among all the day's items holding each term.
	Background map[string]int
	// Totals: the day's terms added to the running totals (at least one
	// item), with their items among all the day's items.
	Totals  []DiscoveryTotal
	Seconds float64
}

// DiscoveryTotal is one term of a day added to the running totals.
type DiscoveryTotal struct {
	DiscoveryTerm
	Background int
}

// WriteDiscoveryDay stores a counted day, and moves the last match of the
// discovered terms seen that day. It writes nothing (false) when the day is
// already there or another replica is writing.
func (s *Store) WriteDiscoveryDay(ctx context.Context, d DiscoveryDay) (bool, error) {
	day := Date(d.Day)
	_, end := s.DayBounds(day)
	written := false
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var locked, done bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, lockDiscover).Scan(&locked); err != nil || !locked {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.keyword_discovery_days WHERE day = $1)`, day).Scan(&done); err != nil || done {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.keyword_discovery_days (day, items, matched, groups, terms, seconds)
			VALUES ($1, $2, $3, $4, $5, $6)`, day, d.Items, d.Matched, len(d.Groups), len(d.Terms), d.Seconds); err != nil {
			return err
		}
		var grps []string
		var counts []int32
		for g, n := range d.Groups {
			grps, counts = append(grps, g), append(counts, int32(n))
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.keyword_group_daily (day, grp, items)
			SELECT $1, g, n FROM unnest($2::text[], $3::int[]) AS u(g, n)`, day, grps, counts); err != nil {
			return err
		}
		for i := 0; i < len(d.Terms); i += 5000 {
			chunk := d.Terms[i:min(i+5000, len(d.Terms))]
			cols := struct {
				grp, kind, term, spelling, entity []string
				items, authors, sources           []int32
			}{}
			for _, t := range chunk {
				cols.grp = append(cols.grp, t.Group)
				cols.kind = append(cols.kind, t.Kind)
				cols.term = append(cols.term, t.Term)
				cols.spelling = append(cols.spelling, t.Spelling)
				cols.entity = append(cols.entity, t.Entity)
				cols.items = append(cols.items, int32(t.Items))
				cols.authors = append(cols.authors, int32(t.Authors))
				cols.sources = append(cols.sources, int32(t.Sources))
			}
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.keyword_term_daily (day, grp, kind, term, items, authors, sources, spelling, entity_id)
				SELECT $1, g, k, t, i, a, s, sp, e FROM unnest($2::text[], $3::text[], $4::text[], $5::int[], $6::int[], $7::int[], $8::text[], $9::text[])
					AS u(g, k, t, i, a, s, sp, e)`,
				day, cols.grp, cols.kind, cols.term, cols.items, cols.authors, cols.sources, cols.spelling, cols.entity); err != nil {
				return err
			}
		}
		var terms []string
		var items []int32
		for t, n := range d.Background {
			terms, items = append(terms, t), append(items, int32(n))
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.term_background_daily (day, term, items)
			SELECT $1, t, n FROM unnest($2::text[], $3::int[]) AS u(t, n)`, day, terms, items); err != nil {
			return err
		}
		if err := writeTotals(ctx, tx, day, d); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.discovered_keywords d SET last_matched_at = $2, updated_at = now()
			FROM analysis.term_background_daily b
			WHERE b.day = $1 AND b.term = d.term AND b.items > 0 AND (d.last_matched_at IS NULL OR d.last_matched_at < $2)`, day, end); err != nil {
			return err
		}
		written = true
		return nil
	})
	return written, err
}

// writeTotals adds a counted day's terms to the running totals (D-095),
// with the group's matched items, the term's background and all items of
// the day, for the lift on the days the term was seen.
func writeTotals(ctx context.Context, tx pgx.Tx, day time.Time, d DiscoveryDay) error {
	for i := 0; i < len(d.Totals); i += 5000 {
		chunk := d.Totals[i:min(i+5000, len(d.Totals))]
		cols := struct {
			grp, kind, term, spelling, entity     []string
			items, authors, sources, gi, bg, alls []int32
		}{}
		for _, t := range chunk {
			cols.grp = append(cols.grp, t.Group)
			cols.kind = append(cols.kind, t.Kind)
			cols.term = append(cols.term, t.Term)
			cols.spelling = append(cols.spelling, t.Spelling)
			cols.entity = append(cols.entity, t.Entity)
			cols.items = append(cols.items, int32(t.Items))
			cols.authors = append(cols.authors, int32(t.Authors))
			cols.sources = append(cols.sources, int32(t.Sources))
			cols.gi = append(cols.gi, int32(d.Groups[t.Group]))
			cols.bg = append(cols.bg, int32(t.Background))
			cols.alls = append(cols.alls, int32(d.Items))
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.keyword_term_totals AS k (grp, kind, term, items, authors, sources, days,
				last_items, group_items, background, all_items, spelling, entity_id, first_day, last_day)
			SELECT g, kd, t, i, a, s, 1, i, gi, b, al, sp, e, $1, $1
			FROM unnest($2::text[], $3::text[], $4::text[], $5::int[], $6::int[], $7::int[], $8::int[], $9::int[], $10::int[], $11::text[], $12::text[])
				AS u(g, kd, t, i, a, s, gi, b, al, sp, e)
			ON CONFLICT (grp, kind, term) DO UPDATE SET items = k.items + EXCLUDED.items, authors = k.authors + EXCLUDED.authors,
				sources = k.sources + EXCLUDED.sources, days = k.days + 1,
				last_items = CASE WHEN EXCLUDED.last_day > k.last_day THEN EXCLUDED.last_items ELSE k.last_items END,
				group_items = k.group_items + EXCLUDED.group_items,
				background = k.background + EXCLUDED.background, all_items = k.all_items + EXCLUDED.all_items,
				entity_id = CASE WHEN k.entity_id = '' THEN EXCLUDED.entity_id ELSE k.entity_id END,
				first_day = LEAST(k.first_day, EXCLUDED.first_day), last_day = GREATEST(k.last_day, EXCLUDED.last_day)`,
			day, cols.grp, cols.kind, cols.term, cols.items, cols.authors, cols.sources, cols.gi, cols.bg, cols.alls,
			cols.spelling, cols.entity); err != nil {
			return err
		}
	}
	return nil
}

// DiscoveredKeys returns the keys of discovered terms whose last match is
// followed: accepted, active, expired in the last 30 days (they come back
// when items match them again), and pinned.
func (s *Store) DiscoveredKeys(ctx context.Context) ([]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT term FROM analysis.discovered_keywords
		WHERE state IN ('accepted', 'active') OR (state = 'expired' AND expires_at > now() - interval '30 days')
		UNION SELECT term FROM analysis.keyword_overrides WHERE action = 'pin' AND lifted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// WindowTerm is a term of a group seen on a day: its running totals over
// every day counted (D-095), and its items that day and over the 7 days
// before (the rising terms).
type WindowTerm struct {
	Group, Kind, Term, Entity, Spelling string
	// Items, Authors, Sources: in all, every day counted.
	Items, Authors, Sources int
	// Today: items on day; Before: items on the 7 days before.
	Today, Before int
	// On the days the term was seen: GroupItems, the group's matched
	// items; Background, the term's items among all items; AllItems, every
	// item.
	GroupItems, Background, AllItems int
}

// DiscoveryWindow returns the terms seen in a group on day with at least
// minItems items in all (that day's included), and how many of the 7 days
// before day are counted.
func (s *Store) DiscoveryWindow(ctx context.Context, day time.Time, minItems int) ([]WindowTerm, int, error) {
	day = Date(day)
	var before int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.keyword_discovery_days WHERE day >= $1::date - 7 AND day < $1`, day).
		Scan(&before); err != nil {
		return nil, 0, err
	}
	// Today from the totals (seen that day); before from the kept daily
	// rows (at least min_daily_items a day: a term seen once a day on the
	// 7 days before reads low there).
	rows, err := s.DB.Query(ctx, `WITH w AS (
			SELECT grp, kind, term, sum(items) AS before
			FROM analysis.keyword_term_daily WHERE day >= $1::date - 7 AND day < $1
			GROUP BY grp, kind, term)
		SELECT k.grp, k.kind, k.term, k.entity_id, k.spelling, k.items, k.authors, k.sources, k.last_items, coalesce(w.before, 0),
			k.group_items, k.background, k.all_items
		FROM analysis.keyword_term_totals k LEFT JOIN w USING (grp, kind, term)
		WHERE k.last_day = $1 AND k.items >= $2
		ORDER BY k.grp, k.items DESC, k.kind, k.term`, day, minItems)
	if err != nil {
		return nil, 0, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (WindowTerm, error) {
		var w WindowTerm
		var gi, bg, all int64
		err := r.Scan(&w.Group, &w.Kind, &w.Term, &w.Entity, &w.Spelling, &w.Items, &w.Authors, &w.Sources, &w.Today, &w.Before,
			&gi, &bg, &all)
		w.GroupItems, w.Background, w.AllItems = int(gi), int(bg), int(all)
		return w, err
	})
	return out, before, err
}

// DiscoveryBlocked returns the blocked terms by group ("" for a block in
// every group): live block overrides, and terms in state blocked.
func (s *Store) DiscoveryBlocked(ctx context.Context) (map[string]map[string]bool, error) {
	rows, err := s.DB.Query(ctx, `SELECT grp, term FROM analysis.keyword_overrides WHERE action = 'block' AND lifted_at IS NULL
		UNION SELECT grp, term FROM analysis.discovered_keywords WHERE state = 'blocked'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var g, t string
		if err := rows.Scan(&g, &t); err != nil {
			return nil, err
		}
		if out[g] == nil {
			out[g] = map[string]bool{}
		}
		out[g][t] = true
	}
	return out, rows.Err()
}

// DiscoveryCandidate is a term found on a day, with its 7-day evidence.
type DiscoveryCandidate struct {
	Group, Kind, Term, Source, Spelling, Entity string
	Items, Authors, Sources                     int
	Trend, Lift                                 float64
	// Today: items on the day itself (its last match is then that day).
	Today int
}

// UpsertDiscoveryCandidates adds new candidates and refreshes the
// evidence of terms already there (any state: a decided term keeps its
// decision; a later change decides when to ask again). It reports, per
// candidate, whether it was added (else refreshed).
func (s *Store) UpsertDiscoveryCandidates(ctx context.Context, day time.Time, cs []DiscoveryCandidate) ([]bool, error) {
	day = Date(day)
	_, end := s.DayBounds(day)
	var added []bool
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		added = added[:0]
		for _, c := range cs {
			var matched *time.Time
			if c.Today > 0 {
				matched = &end
			}
			var inserted bool
			if err := tx.QueryRow(ctx, `INSERT INTO analysis.discovered_keywords
					(grp, term, kind, source, spelling, entity_id, items, authors, sources, trend, lift, evidence_day, last_matched_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
				ON CONFLICT (grp, term) DO UPDATE SET items = EXCLUDED.items, authors = EXCLUDED.authors, sources = EXCLUDED.sources,
					trend = EXCLUDED.trend, lift = EXCLUDED.lift, evidence_day = EXCLUDED.evidence_day,
					last_matched_at = GREATEST(analysis.discovered_keywords.last_matched_at, EXCLUDED.last_matched_at), updated_at = now()
				RETURNING (xmax = 0)`,
				c.Group, c.Term, c.Kind, c.Source, c.Spelling, c.Entity, c.Items, c.Authors, c.Sources, c.Trend, c.Lift, day, matched).
				Scan(&inserted); err != nil {
				return err
			}
			added = append(added, inserted)
		}
		return nil
	})
	return added, err
}

// DiscoveredCount is how many discovered terms a group has in a state.
type DiscoveredCount struct {
	Group, State string
	N            int
}

// DiscoveredCounts counts the discovered terms by group and state.
func (s *Store) DiscoveredCounts(ctx context.Context) ([]DiscoveredCount, error) {
	rows, err := s.DB.Query(ctx, `SELECT grp, state, count(*) FROM analysis.discovered_keywords GROUP BY 1, 2 ORDER BY 1, 2`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (DiscoveredCount, error) {
		var c DiscoveredCount
		err := r.Scan(&c.Group, &c.State, &c.N)
		return c, err
	})
}

// CountedDay is one counted day as the CLI shows it.
type CountedDay struct {
	Day                           time.Time
	Items, Matched, Groups, Terms int
	Seconds                       float64
	CountedAt                     time.Time
}

// DiscoveryDays returns the last n counted days, newest first.
func (s *Store) DiscoveryDays(ctx context.Context, n int) ([]CountedDay, error) {
	rows, err := s.DB.Query(ctx, `SELECT day, items, matched, groups, terms, seconds, counted_at
		FROM analysis.keyword_discovery_days ORDER BY day DESC LIMIT $1`, n)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CountedDay, error) {
		var d CountedDay
		err := r.Scan(&d.Day, &d.Items, &d.Matched, &d.Groups, &d.Terms, &d.Seconds, &d.CountedAt)
		return d, err
	})
}
