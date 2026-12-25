package store

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	contracts "github.com/abdullah95k/securebrand-contracts"
)

// UnlinkedNameTypes are the entity types the portal ties to a brand by
// name.
var UnlinkedNameTypes = []string{"brand", "product", "organization", "media_outlet"}

// UnlinkedNames counts, for one entity type, the unlinked entries of
// readings (no entity ID) by where their name stands, found by the
// contract's rule for names (contracts.NameIndex), which the portal ties
// them to a brand with. An entry counts once, in the first place that fits.
type UnlinkedNames struct {
	Type string
	// Entries is how many there are: the sum of the rest.
	Entries int64
	// InText: the name stands in the item's own text.
	InText int64
	// Page: not in the text, but it is the page's name ("your network" under
	// a brand's post).
	Page int64
	// Context: in neither, but in the post a comment is under.
	Context int64
	// Latin: in none of them, in Latin letters, and the text has no Latin
	// letter: most likely translated.
	Latin int64
	// Unusable: too short or too long for the rule, which never finds it.
	Unusable int64
	// Other: none of these: written differently than in the text.
	Other int64
}

// NewUnlinkedNames gives an empty count for each of UnlinkedNameTypes.
func NewUnlinkedNames() []UnlinkedNames {
	out := make([]UnlinkedNames, len(UnlinkedNameTypes))
	for i, t := range UnlinkedNameTypes {
		out[i].Type = t
	}
	return out
}

// UnlinkedNames counts the unlinked entries of the newest readings of items
// published since a time, at most limit entries, by type. Counts only: no
// name leaves it. Each entry's texts are looked up by their keys: left to
// itself, Postgres joins this many by reading every stored item.
func (s *Store) UnlinkedNames(ctx context.Context, since time.Time, limit int) ([]UnlinkedNames, error) {
	out := NewUnlinkedNames()
	at := map[string]*UnlinkedNames{}
	for i := range out {
		at[out[i].Type] = &out[i]
	}
	err := pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off"); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT m.entity_type, m.name, coalesce(c.text, ''), coalesce(p.source_name, c.source_name, ''),
				CASE WHEN c.kind = 'post' THEN '' ELSE coalesce(p.text, '') END
			FROM (SELECT created_at, content_id, entity_type, name FROM analysis.entity_mentions
				WHERE entity_id IS NULL AND origin = 'text' AND entity_type = ANY($1) AND created_at >= $2
				ORDER BY created_at DESC LIMIT $3) m
			JOIN analysis.content_items c ON c.created_at = m.created_at AND c.content_id = m.content_id
			LEFT JOIN analysis.content_index x ON x.content_id = c.thread_id
			LEFT JOIN analysis.content_items p ON p.created_at = x.created_at AND p.content_id = x.content_id`,
			UnlinkedNameTypes, since, limit)
		if err != nil {
			return err
		}
		var typ, name, text, page, post string
		_, err = pgx.ForEachRow(rows, []any{&typ, &name, &text, &page, &post}, func() error {
			at[typ].Add(name, text, page, post)
			return nil
		})
		return err
	})
	return out, err
}

// Add counts one entry by its name and the texts it may stand in: the
// item's own, the page's name, and the post a comment is under.
func (u *UnlinkedNames) Add(name, text, page, post string) {
	u.Entries++
	if _, err := contracts.NameForms(name); err != nil {
		u.Unusable++
		return
	}
	x := contracts.NewNameIndex([]string{name})
	in := func(s string) bool { return len(x.Find(s)) > 0 }
	switch {
	case in(text):
		u.InText++
	case in(page) || page != "" && len(contracts.NewNameIndex([]string{page}).Find(name)) > 0:
		u.Page++
	case in(post):
		u.Context++
	case latin(name) && !latin(text):
		u.Latin++
	default:
		u.Other++
	}
}

// latin reports whether s has a Latin letter.
func latin(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Latin, r) })
}
