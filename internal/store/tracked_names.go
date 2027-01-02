package store

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/jackc/pgx/v5"
)

// The names the portal's organisations follow (portal.tracked_names.v1,
// owner D-112): the current set, and counts of the comments that hold one.
// All names together show who the clients are: no name is logged, put in a
// metric, a prompt or an agent view, or returned by a report, which points
// at a name by the record's event_id and its place in the list.

// NameSet is one record's whole list.
type NameSet struct {
	EventID string
	SentAt  time.Time
	Names   []string
}

// What StoreNameSet did with a record.
const (
	NameSetStored   = "stored"
	NameSetRepeated = "repeated" // the set held already
	NameSetOlder    = "older"    // not newer than the set held: passed over
)

// NameSetResult counts what storing a record did.
type NameSetResult struct {
	Outcome                    string
	Names, Before, Added, Lost int
}

// StoreNameSet makes a record's list the current set, unless the set held
// is as new. A name no longer listed loses its text and keeps its counts.
func (s *Store) StoreNameSet(ctx context.Context, set NameSet) (NameSetResult, error) {
	var res NameSetResult
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		res = NameSetResult{Outcome: NameSetStored, Names: len(set.Names)}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.tracked_name_set (id) VALUES (true) ON CONFLICT DO NOTHING`); err != nil {
			return err
		}
		var event string
		var sent *time.Time
		if err := tx.QueryRow(ctx, `SELECT event_id, sent_at, names FROM analysis.tracked_name_set FOR UPDATE`).Scan(&event, &sent, &res.Before); err != nil {
			return err
		}
		if sent != nil && !set.SentAt.After(*sent) {
			res = NameSetResult{Outcome: NameSetOlder, Names: res.Before, Before: res.Before}
			if event == set.EventID {
				res.Outcome = NameSetRepeated
			}
			return nil
		}
		names := append([]string{}, set.Names...) // never NULL: an empty list drops every name
		places := make([]int32, len(names))
		for i := range places {
			places[i] = int32(i)
		}
		tag, err := tx.Exec(ctx, `UPDATE analysis.tracked_names SET text = NULL, place = NULL, removed_at = now()
			WHERE text IS NOT NULL AND text <> ALL($1)`, names)
		if err != nil {
			return err
		}
		res.Lost = int(tag.RowsAffected())
		if _, err := tx.Exec(ctx, `UPDATE analysis.tracked_names n SET place = l.place FROM unnest($1::text[], $2::int[]) AS l(text, place)
			WHERE n.text = l.text AND n.place <> l.place`, names, places); err != nil {
			return err
		}
		if tag, err = tx.Exec(ctx, `INSERT INTO analysis.tracked_names (text, place)
			SELECT l.text, l.place FROM unnest($1::text[], $2::int[]) AS l(text, place)
			WHERE NOT EXISTS (SELECT 1 FROM analysis.tracked_names n WHERE n.text = l.text)`, names, places); err != nil {
			return err
		}
		res.Added = int(tag.RowsAffected())
		// Which name each place was, by number (NameChoice).
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.tracked_name_lists (event_id, name_ids)
			SELECT $1, coalesce(array_agg(id ORDER BY place), '{}') FROM analysis.tracked_names WHERE text IS NOT NULL
			ON CONFLICT (event_id) DO NOTHING`, set.EventID); err != nil {
			return err
		}
		if res.Lost > 0 {
			if _, err := tx.Exec(ctx, `DELETE FROM analysis.tracked_name_waiting w USING analysis.tracked_names n
				WHERE n.id = w.name_id AND n.text IS NULL`); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE analysis.tracked_name_set SET event_id = $1, sent_at = $2, names = $3, names_before = $4,
			names_lost = $5, stored_at = now()`, set.EventID, set.SentAt, res.Names, res.Before, res.Lost)
		return err
	})
	if err != nil {
		return NameSetResult{}, fmt.Errorf("tracked names: %w", err)
	}
	return res, nil
}

// NameSetState is the set held; EventID is empty before the first one.
type NameSetState struct {
	EventID             string
	SentAt, StoredAt    time.Time
	Names, Before, Lost int
	// Checked: the count over the latest stored comments, at CheckedAt
	// (zero until this set's is done).
	Checked   NameTotals
	CheckedAt time.Time
	// CheckedHeld: how many of those comments were held unread.
	CheckedHeld int64
	// StatesAt: when a name's state last changed (JudgeNames).
	StatesAt time.Time
}

// ToCount: the set isn't counted over the stored comments yet, or was over
// too few of them to judge a name by, and there may be more by now.
func (s NameSetState) ToCount(now time.Time) bool {
	return s.CheckedAt.IsZero() || s.Checked.Comments < NameMinComments && now.Sub(s.CheckedAt) > nameRecount
}

// nameRecount: how soon a set counted over too few stored comments is
// counted again.
const nameRecount = 10 * time.Minute

// Halved reports a set that lost more than half of the names before it: a
// fault in the portal would look the same.
func (s NameSetState) Halved() bool { return 2*s.Lost > s.Before }

// NameSetState reads the set held.
func (s *Store) NameSetState(ctx context.Context) (NameSetState, error) {
	var st NameSetState
	var sent, stored, checked *time.Time
	var event string
	err := s.DB.QueryRow(ctx, `SELECT event_id, sent_at, stored_at, names, names_before, names_lost, checked_event_id, checked_at,
		checked, checked_named, checked_extra, checked_held, states_at FROM analysis.tracked_name_set`).Scan(&st.EventID, &sent, &stored,
		&st.Names, &st.Before, &st.Lost, &event, &checked, &st.Checked.Comments, &st.Checked.Named, &st.Checked.Extra, &st.CheckedHeld,
		&st.StatesAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return NameSetState{}, nil
	}
	if err != nil {
		return st, fmt.Errorf("tracked names: %w", err)
	}
	if sent != nil {
		st.SentAt = *sent
	}
	if stored != nil {
		st.StoredAt = *stored
	}
	if checked != nil && event == st.EventID {
		st.CheckedAt = *checked
	} else {
		st.Checked, st.CheckedHeld = NameTotals{}, 0
	}
	return st, nil
}

// NameFinder finds the set's names in a text, by the contract's rule
// (contracts.NameIndex), which is also the portal's.
type NameFinder struct {
	EventID  string
	StatesAt time.Time // NameSetState.StatesAt, as loaded
	ids      []int64   // by place
	words    []int     // so many words each, by place
	index    *contracts.NameIndex
	// readable: the names comments are read for (NameReadable), by ID.
	readable map[int64]bool
}

// Len is how many names are looked for.
func (f *NameFinder) Len() int {
	if f == nil {
		return 0
	}
	return len(f.ids)
}

// Find gives the IDs (analysis.tracked_names) of the names text holds.
func (f *NameFinder) Find(text string) []int64 {
	if f.Len() == 0 || strings.TrimSpace(text) == "" {
		return nil
	}
	var ids []int64
	for _, place := range f.index.Find(text) {
		ids = append(ids, f.ids[place])
	}
	return ids
}

// Is says whether a name as a whole is one of the set's, not only holds one.
func (f *NameFinder) Is(name string) bool {
	if f.Len() == 0 {
		return false
	}
	words := len(strings.Fields(contracts.NameTokens(name)))
	return slices.ContainsFunc(f.index.Find(name), func(place int) bool { return f.words[place] == words })
}

// Readable gives those of the names found that comments are read for: not a
// new one still to be judged, nor one held back.
func (f *NameFinder) Readable(ids []int64) []int64 {
	var out []int64
	for _, id := range ids {
		if f.readable[id] {
			out = append(out, id)
		}
	}
	return out
}

// LoadNames reads the set held into a finder.
func (s *Store) LoadNames(ctx context.Context) (*NameFinder, error) {
	rows, err := s.DB.Query(ctx, `SELECT s.event_id, s.states_at, n.id, n.text, n.state FROM analysis.tracked_name_set s
		LEFT JOIN analysis.tracked_names n ON n.text IS NOT NULL ORDER BY n.place`)
	if err != nil {
		return nil, fmt.Errorf("tracked names: %w", err)
	}
	f := &NameFinder{readable: map[int64]bool{}}
	var names []string
	var id *int64
	var text, state *string
	if _, err := pgx.ForEachRow(rows, []any{&f.EventID, &f.StatesAt, &id, &text, &state}, func() error {
		if id != nil {
			f.ids, names = append(f.ids, *id), append(names, *text)
			f.words = append(f.words, len(strings.Fields(contracts.NameTokens(*text))))
			f.readable[*id] = NameReadable(*state)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("tracked names: %w", err)
	}
	f.index = contracts.NewNameIndex(names)
	return f, nil
}

// NameTotals counts comments: looked through, holding a name, and of those
// the extra ones, not read for any other reason.
type NameTotals struct{ Comments, Named, Extra int64 }

// Share is the share of the comments that hold a name.
func (t NameTotals) Share() float64 {
	if t.Comments == 0 {
		return 0
	}
	return float64(t.Named) / float64(t.Comments)
}

// NameCounts is NameTotals, and the comments holding each name by its ID.
type NameCounts struct {
	NameTotals
	ByID map[int64]NameTotals // Comments unused
	// ReadNew, ReadHeld: comments read only because they hold a name, as
	// they came or later from those held; reads: both, by name.
	ReadNew, ReadHeld int64
	reads             map[int64]int64
}

// add counts one comment, looked through.
func (c *NameCounts) add(ids []int64, extra bool) {
	c.Comments++
	if len(ids) == 0 {
		return
	}
	var n int64
	if extra {
		n = 1
	}
	c.Named++
	c.Extra += n
	if c.ByID == nil {
		c.ByID = map[int64]NameTotals{}
	}
	for _, id := range ids {
		t := c.ByID[id]
		t.Named++
		t.Extra += n
		c.ByID[id] = t
	}
}

// read counts one comment read only because of these names.
func (c *NameCounts) read(ids []int64, held bool) {
	if held {
		c.ReadHeld++
	} else {
		c.ReadNew++
	}
	if c.reads == nil {
		c.reads = map[int64]int64{}
	}
	for _, id := range ids {
		c.reads[id]++
	}
}

// columns gives the counts by name as columns, in ID order.
func (c *NameCounts) columns() (ids, named, extra, read []int64) {
	all := map[int64]bool{}
	for id := range c.ByID {
		all[id] = true
	}
	for id := range c.reads {
		all[id] = true
	}
	for _, id := range slices.Sorted(maps.Keys(all)) {
		ids, named, extra, read = append(ids, id), append(named, c.ByID[id].Named), append(extra, c.ByID[id].Extra), append(read, c.reads[id])
	}
	return ids, named, extra, read
}

// queueNameCounts adds a batch's counts to the day's.
func queueNameCounts(b *pgx.Batch, day string, c *NameCounts) {
	if c.Comments == 0 && c.ReadNew == 0 && c.ReadHeld == 0 {
		return
	}
	// In ID order, so two batches lock the same rows in the same order.
	if ids, named, extra, read := c.columns(); len(ids) > 0 {
		b.Queue(`INSERT INTO analysis.tracked_name_daily (day, name_id, named, extra, read)
			SELECT $1::date, u.id, u.named, u.extra, u.read
			FROM unnest($2::bigint[], $3::bigint[], $4::bigint[], $5::bigint[]) AS u(id, named, extra, read) ORDER BY u.id
			ON CONFLICT (day, name_id) DO UPDATE SET named = analysis.tracked_name_daily.named + EXCLUDED.named,
				extra = analysis.tracked_name_daily.extra + EXCLUDED.extra,
				read = analysis.tracked_name_daily.read + EXCLUDED.read`, day, ids, named, extra, read)
	}
	b.Queue(`INSERT INTO analysis.tracked_name_totals (day, comments, named, extra, read_new, read_held) VALUES ($1::date, $2, $3, $4, $5, $6)
		ON CONFLICT (day) DO UPDATE SET comments = analysis.tracked_name_totals.comments + EXCLUDED.comments,
			named = analysis.tracked_name_totals.named + EXCLUDED.named,
			extra = analysis.tracked_name_totals.extra + EXCLUDED.extra,
			read_new = analysis.tracked_name_totals.read_new + EXCLUDED.read_new,
			read_held = analysis.tracked_name_totals.read_held + EXCLUDED.read_held`, day, c.Comments, c.Named, c.Extra, c.ReadNew, c.ReadHeld)
}

// CountStoredNames counts f's names over the latest comments stored, read
// or held, at most limit of them, so a new set's figures are there the day
// it arrives. Once per set, on one pod, and again while there were too few
// comments to judge a name by (NameSetState.ToCount); it reports whether it
// counted.
func (s *Store) CountStoredNames(ctx context.Context, f *NameFinder, limit int) (NameTotals, bool, error) {
	var c NameCounts
	var heldN int64
	done := false
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		c, heldN, done = NameCounts{}, 0, false
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('analysis.tracked_names'))`).Scan(&ok); err != nil || !ok {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.tracked_name_set
			WHERE event_id = $1 AND (checked_event_id <> $1 OR checked < $2 AND checked_at < now() - $3 * interval '1 second'))`,
			f.EventID, NameMinComments, nameRecount.Seconds()).Scan(&ok); err != nil || !ok {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT x.text, x.held FROM (
				(SELECT created_at, text, false AS held FROM analysis.content_items
				 WHERE kind <> 'post' AND status = 'visible' AND text IS NOT NULL ORDER BY created_at DESC LIMIT $1)
				UNION ALL
				(SELECT created_at, item->>'Text', true FROM analysis.comment_holds
				 WHERE read_at IS NULL AND status = 'visible' AND item->>'Text' <> '' ORDER BY created_at DESC LIMIT $1)) x
			ORDER BY x.created_at DESC LIMIT $1`, limit)
		if err != nil {
			return err
		}
		var text string
		var held bool
		if _, err := pgx.ForEachRow(rows, []any{&text, &held}, func() error {
			c.add(f.Find(text), held)
			if held {
				heldN++
			}
			return nil
		}); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE analysis.tracked_name_set SET checked_event_id = $1, checked_at = now(), checked = $2,
			checked_named = $3, checked_extra = $4, checked_held = $5 WHERE event_id = $1`, f.EventID, c.Comments, c.Named, c.Extra, heldN)
		if err != nil || tag.RowsAffected() == 0 {
			return err // a newer set has come: its own count follows
		}
		ids, named, extra, _ := c.columns()
		_, err = tx.Exec(ctx, `UPDATE analysis.tracked_names n SET checked = $4, checked_named = coalesce(u.named, 0),
				checked_extra = coalesce(u.extra, 0)
			FROM analysis.tracked_names m LEFT JOIN unnest($1::bigint[], $2::bigint[], $3::bigint[]) AS u(id, named, extra) ON u.id = m.id
			WHERE n.id = m.id AND m.text IS NOT NULL`, ids, named, extra, c.Comments)
		done = err == nil
		return err
	})
	if err != nil {
		return NameTotals{}, false, fmt.Errorf("tracked names: count over the stored comments: %w", err)
	}
	return c.NameTotals, done, nil
}

// CountText counts one comment's text (an empty one is left out). Whether it
// would have been read anyway isn't known: Extra stays 0.
func (f *NameFinder) CountText(c *NameCounts, text string) {
	if strings.TrimSpace(text) != "" {
		c.add(f.Find(text), false)
	}
}

// CountTexts counts f's names over comment texts, one a line (empty lines
// left out). Which of them would have been read anyway isn't known: Extra
// stays 0.
func (f *NameFinder) CountTexts(r io.Reader) (NameCounts, error) {
	var c NameCounts
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadString('\n')
		f.CountText(&c, line)
		if errors.Is(err, io.EOF) {
			return c, nil
		}
		if err != nil {
			return c, fmt.Errorf("comment texts: %w", err)
		}
	}
}

// A name in more than NameCommonShare of all comments is an everyday word,
// or a brand much talked about; with fewer than NameMinComments looked
// through, its share says nothing yet (the plan for D-112, the master, 22
// Dec).
const (
	NameCommonShare = 0.01
	NameMinComments = 10_000
)

// NameLine is one name's counts, by its place in the current list.
type NameLine struct {
	Place int
	// Daily: over the whole days of the window since the name was listed
	// (Comments: all comments looked through on those days).
	Daily NameTotals
	// Checked: among the latest stored comments (NameSetState.Checked).
	Checked NameTotals
	// State: whether comments are read for it, and why (JudgeNames).
	State string
	id    int64
}

// Counted is what the name is judged by: the days counted once they have
// enough comments, else the stored ones.
func (l NameLine) Counted() NameTotals {
	if l.Daily.Comments < NameMinComments && l.Checked.Comments > l.Daily.Comments {
		return l.Checked
	}
	return l.Daily
}

// Common: enough comments were looked through, and the name is in more
// than NameCommonShare of them.
func (l NameLine) Common() bool {
	n := l.Counted()
	return n.Comments >= NameMinComments && n.Share() > NameCommonShare
}

// NamesReport is what reading every comment that holds a name would add.
type NamesReport struct {
	Set      NameSetState
	From, To time.Time // the window asked for: whole days, To excluded
	// Days of it counted whole (the day counting began is left out).
	Days  int
	Total NameTotals // over those days
	Lines []NameLine // by place
	// Reading: what is read by the names, or would be (NameReading).
	Reading NameReading
	// PerComment is what one comment cost to read over the last CostDays
	// days, batch or real-time as sent, escalation's share included; 0:
	// nothing measured.
	PerComment float64
	CostDays   int
}

// NamesReport reads the counts over the last days whole days, and the cost
// of a comment over the last costDays.
func (s *Store) NamesReport(ctx context.Context, now time.Time, days, costDays int) (NamesReport, error) {
	if days < 1 || costDays < 1 {
		return NamesReport{}, errors.New("tracked names report: days and cost days must be at least 1")
	}
	to := s.DayStart(now)
	r := NamesReport{From: to.AddDate(0, 0, -days), To: to, CostDays: costDays}
	from, until := r.From.Format(time.DateOnly), r.To.Format(time.DateOnly)
	var err error
	if r.Set, err = s.NameSetState(ctx); err != nil {
		return r, err
	}
	fail := func(err error) (NamesReport, error) { return r, fmt.Errorf("tracked names report: %w", err) }
	if err := s.DB.QueryRow(ctx, `SELECT count(*), coalesce(sum(comments), 0)::bigint, coalesce(sum(named), 0)::bigint,
			coalesce(sum(extra), 0)::bigint
		FROM analysis.tracked_name_totals WHERE day >= $1::date AND day < $2::date
			AND day > (SELECT min(day) FROM analysis.tracked_name_totals)`, from, until).
		Scan(&r.Days, &r.Total.Comments, &r.Total.Named, &r.Total.Extra); err != nil {
		return fail(err)
	}
	// The days' counts in one pass, not looked up name by name: there can be
	// 10,000 names.
	rows, err := s.DB.Query(ctx, `WITH d AS (
			SELECT d.name_id, sum(d.named)::bigint AS named, sum(d.extra)::bigint AS extra
			FROM analysis.tracked_name_daily d JOIN analysis.tracked_names n ON n.id = d.name_id
			WHERE d.day >= $1::date AND d.day < $2::date AND d.day > (n.added_at AT TIME ZONE $3)::date GROUP BY d.name_id)
		SELECT n.id, n.place, n.state, n.checked, n.checked_named, n.checked_extra, t.comments, coalesce(d.named, 0), coalesce(d.extra, 0)
		FROM analysis.tracked_names n
		CROSS JOIN LATERAL (SELECT coalesce(sum(comments), 0)::bigint AS comments FROM analysis.tracked_name_totals
			WHERE day >= $1::date AND day < $2::date AND day > (n.added_at AT TIME ZONE $3)::date) t
		LEFT JOIN d ON d.name_id = n.id
		WHERE n.text IS NOT NULL ORDER BY n.place`, from, until, s.Loc.String())
	if err != nil {
		return fail(err)
	}
	if r.Lines, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (NameLine, error) {
		var l NameLine
		return l, row.Scan(&l.id, &l.Place, &l.State, &l.Checked.Comments, &l.Checked.Named, &l.Checked.Extra, &l.Daily.Comments,
			&l.Daily.Named, &l.Daily.Extra)
	}); err != nil {
		return fail(err)
	}
	if err := s.DB.QueryRow(ctx, `WITH r AS (
			SELECT route, sum(cost_usd)::float8 AS usd, sum(items)::float8 AS items FROM analysis.provider_requests
			WHERE created_at >= $1 AND created_at < $2 AND status = 'done' AND cost_usd IS NOT NULL AND items > 0
				AND route IN ('comment', 'post', 'escalation') AND NOT fallback GROUP BY route)
		SELECT coalesce((SELECT usd / items FROM r WHERE route = 'comment')
			+ coalesce((SELECT usd FROM r WHERE route = 'escalation')
				/ (SELECT sum(items) FROM r WHERE route IN ('comment', 'post')), 0), 0)`,
		now.AddDate(0, 0, -costDays), now).Scan(&r.PerComment); err != nil {
		return fail(err)
	}
	if r.Reading, err = s.nameReading(ctx, now, r); err != nil {
		return fail(err)
	}
	return r, nil
}

// WithTexts gives the report's lines counts taken over texts in place of
// the stored comments' (CountTexts), for a set's figures before anything
// is collected.
func (r NamesReport) WithTexts(c NameCounts) NamesReport {
	r.Days, r.Total = 0, NameTotals{}
	r.Set.Checked, r.Set.CheckedAt, r.Reading = c.NameTotals, time.Time{}, NameReading{}
	lines := make([]NameLine, len(r.Lines))
	for i, l := range r.Lines {
		lines[i] = NameLine{Place: l.Place, Checked: c.ByID[l.id], id: l.id}
		lines[i].Checked.Comments = c.Comments
	}
	r.Lines = lines
	return r
}

// Common is how many names are in more than NameCommonShare of all
// comments.
func (r NamesReport) Common() int {
	n := 0
	for _, l := range r.Lines {
		if l.Common() {
			n++
		}
	}
	return n
}
