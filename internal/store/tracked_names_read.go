package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Reading the comments that hold a name the portal's organisations follow
// (owner D-112; the plan the master agreed on 22 Dec):
//
//   - A new name is judged first: in more than NameCommonShare of all
//     comments it is held back, as most likely an everyday word. One that
//     has passed never is by itself, so a brand in a crisis stays read. A
//     person can release a name or hold it back (NameChoice).
//   - At most NamesLimit comments a day are read only because of a name:
//     those that arrive first, then those held unread (the last
//     NamesHeldDays days; 0: none of them), at background priority.
//   - One that came when the day's limit was used up waits for a later day,
//     up to nameWaitDays, and stays here for as long (keepWaiting).
//   - Past half of the day's limit a name waits while others do.

// Whether comments are read for a name, and why (analysis.tracked_names.state).
const (
	NameNew      = "new"      // not enough comments counted yet to judge it: not read
	NameTrial    = "trial"    // read; not yet nameTrialDays whole days counted
	NameOver     = "over"     // held back: over NameCommonShare before it passed
	NamePassed   = "passed"   // read, and never held back by itself
	NameReleased = "released" // read, by a person's choice
	NameHeld     = "held"     // held back, by a person's choice
)

// nameTrialDays: a new name passes when it stays at or under
// NameCommonShare over this many whole days.
const nameTrialDays = 7

// NameReadable reports whether comments are read for a name in this state.
func NameReadable(state string) bool {
	return state == NameTrial || state == NamePassed || state == NameReleased
}

const nameReadableSQL = `('trial', 'passed', 'released')`

// NameChoice points at a name by a record's event_id and the name's place
// in its list, from 0: a person's choice never carries the name.
type NameChoice struct {
	EventID string
	Place   int
}

// nameJudged is one name as it is judged.
type nameJudged struct {
	id     int64
	place  int
	state  string
	passed bool // it passed once
	loud   bool // loud_at is set
	// since: the last nameTrialDays whole days and today, without the day
	// the name came or counting began; days: the whole ones among them.
	since NameTotals
	days  int
	// checked: among the latest stored comments.
	checked NameTotals
}

// judge gives the state the name's counts put it in; choice is a person's
// ("": none).
func (n nameJudged) judge(choice string) string {
	c := n.since
	if c.Comments < NameMinComments && n.checked.Comments > c.Comments {
		c = n.checked
	}
	switch {
	case choice != "":
		return choice
	case n.passed:
		return NamePassed
	case c.Comments < NameMinComments:
		return NameNew
	case c.Share() > NameCommonShare:
		return NameOver
	case n.days >= nameTrialDays && n.since.Comments >= NameMinComments:
		return NamePassed
	}
	return NameTrial
}

// NamePlace is a name by its place in the current list, and its share of a
// day's comments.
type NamePlace struct {
	Place int
	Share float64
}

// NameJudging is what a judging did.
type NameJudging struct {
	EventID string
	// States counts the current names by state.
	States map[string]int
	// Changed: names whose state changed; HeldBack: those of them over
	// NameCommonShare now.
	Changed  int
	HeldBack []NamePlace
	// Loud: names that passed and are over NameCommonShare of a day's
	// comments, still read; NewlyLoud: those that weren't last time.
	Loud      int
	NewlyLoud []NamePlace
	// Unknown: choices whose record we never held, or that name no place
	// in it.
	Unknown []NameChoice
}

// JudgeNames gives each current name its state. One pod at a time; another
// one's turn returns no EventID.
func (s *Store) JudgeNames(ctx context.Context, now time.Time, release, hold []NameChoice) (NameJudging, error) {
	var j NameJudging
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		j = NameJudging{States: map[string]int{}}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('analysis.tracked_names'))`).Scan(&ok); err != nil || !ok {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT event_id FROM analysis.tracked_name_set FOR SHARE`).Scan(&j.EventID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		choices := map[int64]string{}
		for state, list := range map[string][]NameChoice{NameReleased: release, NameHeld: hold} {
			for _, c := range list {
				var id *int64
				err := tx.QueryRow(ctx, `SELECT name_ids[$2] FROM analysis.tracked_name_lists WHERE event_id = $1`, c.EventID, c.Place+1).Scan(&id)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				switch {
				case id == nil:
					j.Unknown = append(j.Unknown, c)
				case state == NameHeld || choices[*id] == "":
					choices[*id] = state // both: held back
				}
			}
		}
		today := s.DayStart(now).Format(time.DateOnly)
		// The latest day with enough comments, for a name that got loud.
		var last *time.Time
		var lastComments int64
		err := tx.QueryRow(ctx, `SELECT day, comments FROM analysis.tracked_name_totals
			WHERE day BETWEEN $1::date - 1 AND $1::date AND comments >= $2 ORDER BY day DESC LIMIT 1`, today, NameMinComments).Scan(&last, &lastComments)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		rows, err := tx.Query(ctx, `WITH w AS (
				SELECT day, comments FROM analysis.tracked_name_totals
				WHERE day >= $1::date - $2::int AND day <= $1::date AND day > (SELECT min(day) FROM analysis.tracked_name_totals)),
			d AS (
				SELECT d.name_id, sum(d.named)::bigint AS named FROM w JOIN analysis.tracked_name_daily d ON d.day = w.day
				JOIN analysis.tracked_names n ON n.id = d.name_id
				WHERE d.day > (n.added_at AT TIME ZONE $3)::date GROUP BY d.name_id)
			SELECT n.id, n.place, n.state, n.passed_at IS NOT NULL, n.loud_at IS NOT NULL, n.checked, n.checked_named, t.comments, t.days,
				coalesce(d.named, 0), coalesce(l.named, 0)
			FROM analysis.tracked_names n
			CROSS JOIN LATERAL (SELECT coalesce(sum(comments), 0)::bigint AS comments, count(*) FILTER (WHERE day < $1::date) AS days
				FROM w WHERE day > (n.added_at AT TIME ZONE $3)::date) t
			LEFT JOIN d ON d.name_id = n.id
			LEFT JOIN analysis.tracked_name_daily l ON l.day = $4::date AND l.name_id = n.id
			WHERE n.text IS NOT NULL ORDER BY n.place`, today, nameTrialDays, s.Loc.String(), last)
		if err != nil {
			return err
		}
		var n nameJudged
		var lastNamed int64
		var ids, drop, search, loud, quiet []int64
		var states []string
		if _, err := pgx.ForEachRow(rows, []any{&n.id, &n.place, &n.state, &n.passed, &n.loud, &n.checked.Comments, &n.checked.Named,
			&n.since.Comments, &n.days, &n.since.Named, &lastNamed}, func() error {
			state := n.judge(choices[n.id])
			j.States[state]++
			if state != n.state {
				ids, states = append(ids, n.id), append(states, state)
				if state == NameOver {
					c := n.since
					if c.Comments < NameMinComments {
						c = n.checked
					}
					j.HeldBack = append(j.HeldBack, NamePlace{n.place, c.Share()})
				}
				switch was, is := NameReadable(n.state), NameReadable(state); {
				case was && !is:
					drop = append(drop, n.id)
				case is && !was:
					search = append(search, n.id)
				}
			}
			day := NameTotals{Comments: lastComments, Named: lastNamed}
			switch over := state == NamePassed && day.Share() > NameCommonShare; {
			case over:
				j.Loud++
				if !n.loud {
					loud = append(loud, n.id)
					j.NewlyLoud = append(j.NewlyLoud, NamePlace{n.place, day.Share()})
				}
			case n.loud && (state != NamePassed || lastComments > 0):
				quiet = append(quiet, n.id)
			}
			return nil
		}); err != nil {
			return err
		}
		j.Changed = len(ids)
		b := &pgx.Batch{}
		if len(ids) > 0 {
			b.Queue(`UPDATE analysis.tracked_names n SET state = u.state, state_at = now(),
				passed_at = CASE WHEN u.state = 'passed' THEN coalesce(n.passed_at, now()) ELSE n.passed_at END
				FROM unnest($1::bigint[], $2::text[]) AS u(id, state) WHERE n.id = u.id`, ids, states)
			b.Queue(`UPDATE analysis.tracked_name_set SET states_at = clock_timestamp()`)
		}
		if len(drop) > 0 {
			b.Queue(`DELETE FROM analysis.tracked_name_waiting WHERE name_id = ANY($1)`, drop)
		}
		if turned := slices.Concat(drop, search); len(turned) > 0 {
			b.Queue(`UPDATE analysis.tracked_names SET searched_at = NULL, searching = false WHERE id = ANY($1)`, turned)
		}
		if len(loud) > 0 {
			b.Queue(`UPDATE analysis.tracked_names SET loud_at = now() WHERE id = ANY($1)`, loud)
		}
		if len(quiet) > 0 {
			b.Queue(`UPDATE analysis.tracked_names SET loud_at = NULL WHERE id = ANY($1)`, quiet)
		}
		if b.Len() == 0 {
			return nil
		}
		return tx.SendBatch(ctx, b).Close()
	})
	if err != nil {
		return NameJudging{}, fmt.Errorf("tracked names: judge: %w", err)
	}
	return j, nil
}

// nameDay is one day's reading by the names: how many comments, and how
// many a name has had.
type nameDay struct {
	limit, used int64
	read        map[int64]int64
}

// half is what a name may take of the day while others wait.
func (d *nameDay) half() int64 { return (d.limit + 1) / 2 }

// take counts a comment holding these names, if the day has room for it and
// one of them is under its half.
func (d *nameDay) take(ids []int64) bool {
	if d.used >= d.limit || !slices.ContainsFunc(ids, func(id int64) bool { return d.read[id] < d.half() }) {
		return false
	}
	d.add(ids)
	return true
}

func (d *nameDay) add(ids []int64) {
	d.used++
	for _, id := range ids {
		d.read[id]++
	}
}

// nameDay reads the day's reading so far, with the names that had at least
// least comments. Batches at the same time don't see each other's: together
// they can pass the limit by less than one batch each.
func (s *Store) nameDay(ctx context.Context, tx pgx.Tx, day string, least int64) (*nameDay, int64, error) {
	d := &nameDay{limit: s.NamesLimit, read: map[int64]int64{}}
	var held int64
	err := tx.QueryRow(ctx, `SELECT read_new + read_held, read_held FROM analysis.tracked_name_totals WHERE day = $1::date`, day).Scan(&d.used, &held)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	rows, err := tx.Query(ctx, `SELECT name_id, read FROM analysis.tracked_name_daily WHERE day = $1::date AND read >= $2`, day, max(least, 1))
	if err != nil {
		return nil, 0, err
	}
	var id, n int64
	_, err = pgx.ForEachRow(rows, []any{&id, &n}, func() error {
		d.read[id] = n
		return nil
	})
	return d, held, err
}

// nameBatch is one ingest batch's view of the names: what it counts, and
// what it may still read today. Nothing is asked of the database before a
// comment is looked through.
type nameBatch struct {
	s      *Store
	tx     pgx.Tx
	day    string
	ids    []string // the batch's items
	counts NameCounts
	held   map[string]bool
	today  *nameDay
}

// isHeld: the comment came before and is held unread, or was until it left
// for ClickHouse alone (Store.HoldsGo; the comment network has it then). A
// collector sends a comment again each time it reads the post; it was counted
// when it first came, and waits its turn.
func (b *nameBatch) isHeld(ctx context.Context, id string) (bool, error) {
	if b.held == nil {
		rows, err := b.tx.Query(ctx, `SELECT content_id FROM analysis.comment_holds WHERE content_id = ANY($1)`, b.ids)
		if err != nil {
			return false, err
		}
		b.held = map[string]bool{}
		var held string
		if _, err := pgx.ForEachRow(rows, []any{&held}, func() error {
			b.held[held] = true
			return nil
		}); err != nil {
			return false, err
		}
		if b.s.HoldsGo && b.s.AudienceEdges {
			came, err := cameBefore(ctx, b.tx, b.ids)
			if err != nil {
				return false, err
			}
			for _, id := range came {
				b.held[id] = true
			}
		}
	}
	return b.held[id], nil
}

// take: a comment that just came may be read for these names today.
func (b *nameBatch) take(ctx context.Context, ids []int64) (bool, error) {
	if b.today == nil {
		var err error
		half := (b.s.NamesLimit + 1) / 2
		if b.today, _, err = b.s.nameDay(ctx, b.tx, b.day, half-int64(len(b.ids))); err != nil {
			return false, err
		}
	}
	return b.today.take(ids), nil
}

// queueNameWaiting puts a held comment on the work list of comments to read
// for these names.
func queueNameWaiting(b *pgx.Batch, it *core.Item, ids []int64) {
	b.Queue(`INSERT INTO analysis.tracked_name_waiting (content_id, name_id, created_at) SELECT $1, unnest($2::bigint[]), $3
		ON CONFLICT DO NOTHING`, it.ContentID, ids, it.CreatedAt)
}

// nameWaitDays: a comment that holds a name waits no longer than this for its
// turn, or NamesHeldDays if that is more.
const nameWaitDays = 30

// nameWaits reports whether a held comment that holds a name waits for its
// turn. One that came before, maybe before its name was read, only does as far
// back as held comments are read at all.
func (s *Store) nameWaits(it *core.Item, first bool, now time.Time) bool {
	days := s.NamesHeldDays
	if first {
		days = max(days, nameWaitDays)
	}
	return it.CreatedAt.After(now.AddDate(0, 0, -days))
}

// nameSettle: how long after a name's state changed the held comments are
// searched for it. By then every ingest pod knows, and puts the ones that
// arrive on the work list itself.
var nameSettle = 2 * time.Minute

// NameSearch is what a step of the search did.
type NameSearch struct {
	Looked, Found int
	More          bool // the search goes on
}

// SearchHeldNames looks through the next slice of the comments held unread
// over the last NamesHeldDays days, newest first, for the names that are
// read and weren't searched for yet: after the first switch all of them,
// later each new one. Those found go on the work list (ReadHeldNames). One
// pod at a time. With NamesHeldDays 0 nothing is searched.
func (s *Store) SearchHeldNames(ctx context.Context, now time.Time, f *NameFinder, slice int) (NameSearch, error) {
	var r NameSearch
	if s.NamesHeldDays <= 0 {
		return r, nil
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		r = NameSearch{}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('analysis.tracked_names.search'))`).Scan(&ok); err != nil || !ok {
			return err
		}
		var event, id string
		var states time.Time
		var at *time.Time
		if err := tx.QueryRow(ctx, `SELECT event_id, states_at, search_at, search_id FROM analysis.tracked_name_set`).Scan(&event, &states, &at, &id); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if event != f.EventID || !states.Equal(f.StatesAt) {
			return nil // the names are loaded again first
		}
		if at == nil {
			tag, err := tx.Exec(ctx, `UPDATE analysis.tracked_names SET searching = true
				WHERE text IS NOT NULL AND state IN `+nameReadableSQL+` AND searched_at IS NULL AND state_at <= $1`, now.Add(-nameSettle))
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			from := now.AddDate(0, 0, 1) // a platform's clock can be ahead
			at, id = &from, ""
		}
		rows, err := tx.Query(ctx, `SELECT id FROM analysis.tracked_names WHERE searching AND text IS NOT NULL`)
		if err != nil {
			return err
		}
		searching := map[int64]bool{}
		var name int64
		if _, err := pgx.ForEachRow(rows, []any{&name}, func() error { searching[name] = true; return nil }); err != nil {
			return err
		}
		if len(searching) > 0 { // else all of them went meanwhile
			if rows, err = tx.Query(ctx, `SELECT content_id, created_at, coalesce(item->>'Text', ''), read_at IS NULL AND status = 'visible'
				FROM analysis.comment_holds WHERE (created_at, content_id) < ($1, $2) AND created_at >= $3
				ORDER BY created_at DESC, content_id DESC LIMIT $4`, *at, id, now.AddDate(0, 0, -s.NamesHeldDays), slice); err != nil {
				return err
			}
			var text string
			var created time.Time
			var unread bool
			var found []string
			var names []int64
			var times []time.Time
			if _, err := pgx.ForEachRow(rows, []any{&id, &created, &text, &unread}, func() error {
				r.Looked++
				if !unread {
					return nil
				}
				hit := false
				for _, n := range f.Find(text) {
					if searching[n] {
						found, names, times, hit = append(found, id), append(names, n), append(times, created), true
					}
				}
				if hit {
					r.Found++
				}
				return nil
			}); err != nil {
				return err
			}
			if len(found) > 0 {
				if _, err := tx.Exec(ctx, `INSERT INTO analysis.tracked_name_waiting (content_id, name_id, created_at)
					SELECT * FROM unnest($1::text[], $2::bigint[], $3::timestamptz[]) ON CONFLICT DO NOTHING`, found, names, times); err != nil {
					return err
				}
			}
			if r.Looked == slice {
				r.More = true
				_, err = tx.Exec(ctx, `UPDATE analysis.tracked_name_set SET search_at = $1, search_id = $2`, created, id)
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.tracked_names SET searching = false, searched_at = now() WHERE searching`); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE analysis.tracked_name_set SET search_at = NULL, search_id = ''`)
		return err
	})
	if err != nil {
		return NameSearch{}, fmt.Errorf("tracked names: search the held comments: %w", err)
	}
	return r, nil
}

// ForgetNameSearch has the held comments searched again for every name,
// once reading by the names is on, and empties the work list: while it is
// off, arriving comments don't go on it, and those on it would stay here
// without end.
func (s *Store) ForgetNameSearch(ctx context.Context) error {
	for _, q := range []string{
		`UPDATE analysis.tracked_names SET searched_at = NULL, searching = false WHERE searched_at IS NOT NULL OR searching`,
		`UPDATE analysis.tracked_name_set SET search_at = NULL, search_id = '' WHERE search_at IS NOT NULL`,
		`DELETE FROM analysis.tracked_name_waiting`,
	} {
		if _, err := s.DB.Exec(ctx, q); err != nil {
			return fmt.Errorf("tracked names: %w", err)
		}
	}
	return nil
}

// HeldNames is what a pass over the work list did.
type HeldNames struct {
	Read map[string]map[string]int // by platform and reason
	N    int                       // comments read for their names
}

// ReadHeldNames stores up to most held comments that hold a name, newest
// first, to be read at background priority (through Ingest, with plan). It
// leaves the day's room for the comments still to come: as many as came on
// the busiest of the last 7 days, for the part of the day that is left. A
// name past half of the day's limit goes last, once no other one waits.
// Those that waited too long leave the list unread. One pod at a time.
func (s *Store) ReadHeldNames(ctx context.Context, now time.Time, f *NameFinder, most int, plan Planner) (HeldNames, error) {
	run := HeldNames{Read: map[string]map[string]int{}}
	if s.NamesLimit <= 0 || s.CommentTop <= 0 {
		return run, nil
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('analysis.tracked_names.read'))`).Scan(&ok); err != nil || !ok {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM analysis.tracked_name_waiting WHERE created_at < $1`,
			now.AddDate(0, 0, -max(s.NamesHeldDays, nameWaitDays))); err != nil {
			return err
		}
		// Only with the names as they are now: a comment is read by them
		// or leaves the list. How many wait in the queue doesn't count: the
		// day's limit is what keeps these from filling it.
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.tracked_name_set WHERE event_id = $1 AND states_at = $2)
			AND EXISTS (SELECT 1 FROM analysis.tracked_name_waiting)`, f.EventID, f.StatesAt).Scan(&ok); err != nil || !ok {
			return err
		}
		start := s.DayStart(now)
		day := start.Format(time.DateOnly)
		d, _, err := s.nameDay(ctx, tx, day, 1)
		if err != nil {
			return err
		}
		var busiest float64
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(x.n), 0)::float8 FROM (
				SELECT sum(LEAST(d.extra, $2)) AS n FROM analysis.tracked_name_daily d JOIN analysis.tracked_names n ON n.id = d.name_id
				WHERE d.day >= $1::date - 7 AND d.day < $1::date AND n.text IS NOT NULL AND n.state IN `+nameReadableSQL+`
				GROUP BY d.day) x`, day, d.half()).Scan(&busiest); err != nil {
			return err
		}
		end := s.DayStart(start.Add(36 * time.Hour))
		left := float64(end.Sub(now)) / float64(end.Sub(start))
		n := min(int64(most), d.limit-d.used-int64(math.Ceil(busiest*left)))
		if n <= 0 {
			return nil
		}
		var past []int64
		for id, read := range d.read {
			if read >= d.half() {
				past = append(past, id)
			}
		}
		ids, err := waitingNames(ctx, tx, n, past, d)
		if err == nil && len(ids) == 0 && len(past) > 0 {
			ids, err = waitingNames(ctx, tx, n, nil, nil)
		}
		if err != nil || len(ids) == 0 {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+heldItem+` FROM analysis.comment_holds h WHERE content_id = ANY($1) AND status = 'visible' AND read_at IS NULL`, ids)
		if err != nil {
			return err
		}
		recs, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
		if err != nil {
			return err
		}
		items := make([]*core.Item, len(recs))
		for i, rec := range recs {
			if items[i], err = readHold(rec); err != nil {
				return errors.New("a held comment can't be read") // never its text
			}
			items[i].ReadAs = core.ReadBrand
		}
		for _, group := range groupByPlatform(items) {
			st, err := s.Ingest(ctx, group, plan)
			if err != nil {
				return err // still on the list; what is stored isn't read twice
			}
			run.Read[group[0].Platform] = st.Reads
			run.N += int(st.NamesHeld)
		}
		// Read now, or before for another reason, or no longer to be read.
		_, err = tx.Exec(ctx, `DELETE FROM analysis.tracked_name_waiting WHERE content_id = ANY($1)`, ids)
		return err
	})
	if err != nil {
		return run, fmt.Errorf("tracked names: read the held comments: %w", err)
	}
	return run, nil
}

// waitingNames picks up to n comments from the work list, newest first,
// that hold a name outside past; with d, only while one of their names is
// under its half of the day.
func waitingNames(ctx context.Context, tx pgx.Tx, n int64, past []int64, d *nameDay) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT c.content_id, array_agg(w.name_id)
		FROM (SELECT DISTINCT created_at, content_id FROM analysis.tracked_name_waiting WHERE name_id <> ALL(coalesce($1::bigint[], '{}'))
			ORDER BY created_at DESC, content_id LIMIT $2) c
		JOIN analysis.tracked_name_waiting w ON w.content_id = c.content_id
		GROUP BY c.created_at, c.content_id ORDER BY c.created_at DESC, c.content_id`, past, n)
	if err != nil {
		return nil, err
	}
	var ids []string
	var id string
	var names []int64
	_, err = pgx.ForEachRow(rows, []any{&id, &names}, func() error {
		if d == nil || d.take(names) {
			ids = append(ids, id)
		}
		return nil
	})
	return ids, err
}

// NamesToday gives how many comments were read only for a name since
// midnight, and how many held ones wait to be.
func (s *Store) NamesToday(ctx context.Context, now time.Time) (read, waiting int64, err error) {
	err = s.DB.QueryRow(ctx, `SELECT coalesce((SELECT read_new + read_held FROM analysis.tracked_name_totals WHERE day = $1::date), 0),
		(SELECT count(DISTINCT content_id) FROM analysis.tracked_name_waiting)`, s.DayStart(now).Format(time.DateOnly)).Scan(&read, &waiting)
	if err != nil {
		err = fmt.Errorf("tracked names: %w", err)
	}
	return read, waiting, err
}

// NameReading is what is read by the names, for the report.
type NameReading struct {
	// Today: comments read only for a name since midnight, as they came
	// and from those held.
	New, Held int64
	// Waiting: held comments on the work list. Searching: the held ones
	// are still looked through.
	Waiting   int64
	Searching bool
	// Extra: comments a day read only for a name that isn't held back,
	// over the report's days (or of the stored comments counted, when no
	// day is); one holding two names counts twice.
	Extra int64
	// OneOff: about how many comments held unread over the last 30 days
	// hold a name that isn't held back: what the first switch adds, once. None
	// when no held comments are read for a name (NamesHeldDays 0).
	OneOff int64
}

// nameOneOffDays: the window OneOff is estimated over.
const nameOneOffDays = 30

func (s *Store) nameReading(ctx context.Context, now time.Time, r NamesReport) (NameReading, error) {
	var n NameReading
	if err := s.DB.QueryRow(ctx, `SELECT coalesce((SELECT read_new FROM analysis.tracked_name_totals WHERE day = $1::date), 0),
			coalesce((SELECT read_held FROM analysis.tracked_name_totals WHERE day = $1::date), 0),
			(SELECT count(DISTINCT content_id) FROM analysis.tracked_name_waiting),
			$2 > 0 AND (coalesce((SELECT search_at IS NOT NULL FROM analysis.tracked_name_set), false)
				OR EXISTS (SELECT 1 FROM analysis.tracked_names WHERE text IS NOT NULL AND searched_at IS NULL AND state IN `+nameReadableSQL+`))`,
		s.DayStart(now).Format(time.DateOnly), s.NamesHeldDays).Scan(&n.New, &n.Held, &n.Waiting, &n.Searching); err != nil {
		return n, err
	}
	var checked int64
	for _, l := range r.Lines {
		if l.State != NameOver && l.State != NameHeld {
			n.Extra += l.Daily.Extra
			checked += l.Checked.Extra
		}
	}
	if r.Days == 0 {
		n.Extra = checked
	}
	if s.NamesHeldDays > 0 && r.Set.CheckedHeld > 0 && checked > 0 {
		var held int64
		if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.comment_holds
			WHERE created_at >= $1 AND read_at IS NULL AND status = 'visible'`, now.AddDate(0, 0, -nameOneOffDays)).Scan(&held); err != nil {
			return n, err
		}
		n.OneOff = min(held, int64(math.Round(float64(held)*float64(checked)/float64(r.Set.CheckedHeld))))
	}
	return n, nil
}
