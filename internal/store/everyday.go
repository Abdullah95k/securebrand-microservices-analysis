package store

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// The comparison of search words between accounts tied to Iraq and accounts
// from abroad (analysis.keywords.discover.everyday, migration 00096). Counts
// only: no account, post or word is logged.

// ComparedWord is a discovered term (Group and Key: its row) or a variant
// (Group: its keyword's ID, Key: its own), with what the comparison found.
type ComparedWord struct {
	Variant                  bool
	Group, Key, Spelling     string
	Everyday                 bool
	Home, Away, AwayAccounts int
	Times                    float64
}

// Comparison is one comparison's totals.
type Comparison struct {
	Day                        time.Time
	HomeAccounts, AwayAccounts int
	HomePosts, AwayPosts       int
	Terms, EverydayTerms       int
	Variants, EverydayVariants int
	ComparedAt                 time.Time
	Seconds                    float64
}

// ComparedAccount is an account whose posts are read for the comparison:
// tied to Iraq, or (Away) perhaps from abroad. Posts: how many it has.
type ComparedAccount struct {
	ID    string
	Away  bool
	Posts int
}

// ComparisonDone reports whether the words were compared for a day.
func (s *Store) ComparisonDone(ctx context.Context, day time.Time) (bool, error) {
	var done bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.keyword_comparisons WHERE day = $1)`, Date(day)).Scan(&done)
	return done, err
}

// ComparedWords returns what is compared: every discovered term but the
// rejected ones (the blocked ones too: how many of them the rule finds by
// itself says how good it is), and the listed keywords' current variants.
func (s *Store) ComparedWords(ctx context.Context) ([]ComparedWord, error) {
	rows, err := s.DB.Query(ctx, `SELECT false, grp, term, spelling, everyday FROM analysis.discovered_keywords WHERE state <> 'rejected'
		UNION ALL
		SELECT true, v.keyword_id, v.variant_id, v.spelling, v.everyday FROM analysis.keyword_variants v
		JOIN analysis.keywords k ON k.keyword_id = v.keyword_id WHERE k.listed AND v.last_version = k.version
		ORDER BY 1, 2, 3`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ComparedWord, error) {
		var w ComparedWord
		err := r.Scan(&w.Variant, &w.Group, &w.Key, &w.Spelling, &w.Everyday)
		return w, err
	})
}

const (
	// comparedAudience: an account's audience is told by its comments of this
	// many days, comparedClear of them or more with a clear language. These
	// are the lines that found the pages from abroad on 2 January 2027.
	comparedAudience = 8
	comparedClear    = 50
)

// ComparedAccounts returns the accounts with posts in [from, to) that are
// tied to Iraq (an Iraqi place, or at least half of their commenters' clear
// comments Iraqi or Kurdish) or may be from abroad (no Iraqi place, minAway
// posts or more, and fewer than 1 in 10 of those comments; never a page that
// a client owns or watches). Every other account is left out: with too few
// clear comments nobody can say. Places and clients' pages are kept under the
// contract's form of an account's ID (core.AccountForms), posts under either.
func (s *Store) ComparedAccounts(ctx context.Context, from, to time.Time, minAway int) ([]ComparedAccount, error) {
	since := to.AddDate(0, 0, -comparedAudience)
	rows, err := s.DB.Query(ctx, `WITH p AS MATERIALIZED (
			SELECT source_id AS id, replace(source_id, 'fb:page:', 'fb:account:') AS account, count(*) AS posts FROM analysis.content_items
			WHERE kind = 'post' AND status = 'visible' AND created_at >= $1 AND created_at < $2 AND source_id <> '' GROUP BY 1, 2),
		c AS (
			SELECT a.source_id AS id, `+readLanguage+` AS value, count(*) AS n FROM analysis.analyses a
			WHERE a.is_current AND a.kind <> 'post' AND a.created_at >= $3 AND a.created_at < $2 GROUP BY 1, 2
			UNION ALL
			SELECT n.account_id, v.value, count(*) FROM analysis.audience_comments l
			JOIN analysis.language_values v ON v.code = l.read_flags >> `+strconv.Itoa(leftLanguage)+`
			JOIN analysis.account_numbers n ON n.num = l.owner
			WHERE l.read_text IS NOT NULL AND l.day >= $4::date AND l.day < $5::date GROUP BY 1, 2),
		m AS MATERIALIZED (
			SELECT id, sum(n) AS clear, coalesce(sum(n) FILTER (WHERE value IN ('iraqi', 'ckb', 'kmr')), 0) AS ours FROM c
			WHERE value NOT IN ('', 'ar', 'msa', 'other_arabic') GROUP BY 1),
		x AS (
			SELECT p.id, p.account, p.posts, coalesce(l.country, '') = 'IQ' AS iraqi, coalesce(m.clear, 0) AS clear, coalesce(m.ours, 0) AS ours
			FROM p LEFT JOIN m ON m.id = p.id LEFT JOIN analysis.account_locations l ON l.account_id = p.account)
		SELECT id, false, posts FROM x WHERE iraqi OR (clear >= $6 AND ours * 2 >= clear)
		UNION ALL
		SELECT id, true, posts FROM x WHERE NOT iraqi AND posts >= $7 AND clear >= $6 AND ours * 10 < clear
			AND NOT EXISTS (SELECT 1 FROM analysis.portal_sources s WHERE s.account_id = x.account AND s.removed_at IS NULL)
		ORDER BY 2, 1`, from, to, since, since.Format(time.DateOnly), to.Format(time.DateOnly), comparedClear, minAway)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ComparedAccount, error) {
		var a ComparedAccount
		err := r.Scan(&a.ID, &a.Away, &a.Posts)
		return a, err
	})
}

// ScanComparedPosts calls fn for the posts of [from, to) of the accounts:
// of each side the given share, always the same posts.
func (s *Store) ScanComparedPosts(ctx context.Context, from, to time.Time, accounts []ComparedAccount, home, away float64,
	fn func(text string, hashtags []string, source string, away bool)) error {
	ids, sides := make([]string, len(accounts)), make([]bool, len(accounts))
	for i, a := range accounts {
		ids[i], sides[i] = a.ID, a.Away
	}
	const parts = 1 << 20
	rows, err := s.DB.Query(ctx, `SELECT coalesce(c.text, ''), coalesce(c.hashtags, '{}'), c.source_id, a.away
		FROM analysis.content_items c JOIN unnest($3::text[], $4::bool[]) AS a(id, away) ON a.id = c.source_id
		WHERE c.created_at >= $1 AND c.created_at < $2 AND c.kind = 'post' AND c.status = 'visible'
			AND (hashtext(c.content_id) & `+strconv.Itoa(parts-1)+`) < CASE WHEN a.away THEN $6::int ELSE $5::int END`,
		from, to, ids, sides, int(home*parts), int(away*parts))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var text, source string
		var hashtags []string
		var abroad bool
		if err := rows.Scan(&text, &hashtags, &source, &abroad); err != nil {
			return err
		}
		fn(text, hashtags, source, abroad)
	}
	return rows.Err()
}

// WriteComparison keeps a comparison: its totals, and what it found about
// each word. It writes nothing (false) when the day is there already or
// another replica is writing.
func (s *Store) WriteComparison(ctx context.Context, c Comparison, words []ComparedWord) (bool, error) {
	written := false
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, lockDiscover).Scan(&locked); err != nil || !locked {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.keyword_comparisons (day, home_accounts, away_accounts, home_posts, away_posts,
				terms, everyday_terms, variants, everyday_variants, seconds)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT (day) DO NOTHING`, Date(c.Day), c.HomeAccounts, c.AwayAccounts,
			c.HomePosts, c.AwayPosts, c.Terms, c.EverydayTerms, c.Variants, c.EverydayVariants, c.Seconds)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		for _, t := range []struct {
			table, group, key string
			variant           bool
		}{{"discovered_keywords", "grp", "term", false}, {"keyword_variants", "keyword_id", "variant_id", true}} {
			var groups, keys []string
			var home, away, accounts []int32
			var times []float32
			var everyday []bool
			for _, w := range words {
				if w.Variant != t.variant {
					continue
				}
				groups, keys = append(groups, w.Group), append(keys, w.Key)
				home, away, accounts = append(home, int32(w.Home)), append(away, int32(w.Away)), append(accounts, int32(w.AwayAccounts)) // #nosec G115 -- at most the posts read
				times, everyday = append(times, float32(w.Times)), append(everyday, w.Everyday)
			}
			if len(keys) == 0 {
				continue
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE analysis.%s t SET home_posts = u.home, away_posts = u.away, away_accounts = u.accounts,
					times = u.times, everyday = u.everyday, compared_at = now()
				FROM unnest($1::text[], $2::text[], $3::int[], $4::int[], $5::int[], $6::real[], $7::bool[])
					AS u(g, k, home, away, accounts, times, everyday)
				WHERE t.%s = u.g AND t.%s = u.k`, t.table, t.group, t.key),
				groups, keys, home, away, accounts, times, everyday); err != nil {
				return err
			}
		}
		written = true
		return nil
	})
	return written, err
}

// settleEveryday sets what the collectors are to be told of each active
// term because of the comparison (apply: an everyday word, unless a person
// pinned it), and moves the version of those it changes, so they go out
// again. Without apply every term goes back to what the model said.
func settleEveryday(ctx context.Context, tx pgx.Tx, apply bool) (int, error) {
	tag, err := tx.Exec(ctx, `UPDATE analysis.discovered_keywords d SET everyday_out = NOT d.everyday_out,
			version = analysis.next_version(d.version), updated_at = now()
		WHERE d.state = 'active' AND d.everyday_out <> ($1 AND d.everyday AND NOT EXISTS (SELECT 1 FROM analysis.keyword_overrides o
			WHERE o.lifted_at IS NULL AND o.action = 'pin' AND o.term = d.term AND o.grp = d.grp))`, apply)
	return int(tag.RowsAffected()), err
}

// SettleVariants does the same for the listed keywords' current variants:
// a keyword one of whose variants changes goes out again with its whole set,
// as the next version of it (no model is asked). It gives the variants
// changed.
func (s *Store) SettleVariants(ctx context.Context, apply bool) (int, error) {
	changed := 0
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// The keyword's row first, as the run that writes its variants does.
		ids, err := keywordIDs(ctx, tx, `SELECT k.keyword_id FROM analysis.keywords k WHERE k.listed AND k.version > 0
			AND EXISTS (SELECT 1 FROM analysis.keyword_variants v WHERE v.keyword_id = k.keyword_id AND v.last_version = k.version
				AND v.everyday_out <> ($1 AND v.everyday)) ORDER BY k.keyword_id FOR UPDATE OF k`, apply)
		if err != nil {
			return err
		}
		for _, id := range ids {
			var n int
			if err := tx.QueryRow(ctx, `WITH k AS (SELECT version AS old, analysis.next_version(version) AS new FROM analysis.keywords WHERE keyword_id = $1),
				up AS (UPDATE analysis.keywords SET version = k.new FROM k WHERE keyword_id = $1),
				v AS (UPDATE analysis.keyword_variants v SET last_version = k.new, everyday_out = $2 AND v.everyday FROM k
					WHERE v.keyword_id = $1 AND v.last_version = k.old RETURNING (SELECT o.everyday_out FROM analysis.keyword_variants o
						WHERE o.keyword_id = v.keyword_id AND o.variant_id = v.variant_id) <> v.everyday_out AS moved)
				SELECT count(*) FILTER (WHERE moved) FROM v`, id, apply).Scan(&n); err != nil {
				return err
			}
			changed += n
			if err := publishKeywordVariants(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
	return changed, err
}

// EverydayKeywordIDs returns the keyword IDs that say nothing about an
// account found by a search for them: variants and discovered terms the
// collectors were told are everyday words, and terms a person blocked.
func (s *Store) EverydayKeywordIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.DB.Query(ctx, `SELECT keyword_id FROM analysis.discovered_keywords WHERE keyword_id IS NOT NULL AND (everyday_out OR state = 'blocked')
		UNION SELECT variant_id FROM analysis.keyword_variants WHERE everyday_out`)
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

// Comparisons returns the last n comparisons, newest first.
func (s *Store) Comparisons(ctx context.Context, n int) ([]Comparison, error) {
	rows, err := s.DB.Query(ctx, `SELECT day, home_accounts, away_accounts, home_posts, away_posts, terms, everyday_terms, variants,
			everyday_variants, compared_at, seconds FROM analysis.keyword_comparisons ORDER BY day DESC LIMIT $1`, n)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Comparison, error) {
		var c Comparison
		err := r.Scan(&c.Day, &c.HomeAccounts, &c.AwayAccounts, &c.HomePosts, &c.AwayPosts, &c.Terms, &c.EverydayTerms, &c.Variants,
			&c.EverydayVariants, &c.ComparedAt, &c.Seconds)
		return c, err
	})
}

// ComparedCount is how many words of a kind stand where: TooFew (seen too
// seldom abroad to judge), and the others by how many times as frequent they
// are at accounts tied to Iraq (Bands: under 1, 1 to 2, 2 to 3, 3 to 5, 5 to
// 10, 10 and more). Everyday: the rule's answer; Out: what the collectors
// were told.
type ComparedCount struct {
	Kind                                   string
	Words, Compared, TooFew, Everyday, Out int
	Bands                                  [6]int
}

// ComparedCounts counts the words by kind: active, new (found, not yet
// out), pinned and blocked terms, and variants (apart: those the model
// already called ambiguous). minPosts and minAccounts are the rule's.
func (s *Store) ComparedCounts(ctx context.Context, minPosts, minAccounts int) ([]ComparedCount, error) {
	rows, err := s.DB.Query(ctx, `WITH w AS (
			SELECT CASE WHEN EXISTS (SELECT 1 FROM analysis.keyword_overrides o WHERE o.lifted_at IS NULL AND o.action = 'pin'
						AND o.term = d.term AND o.grp = d.grp) THEN '3 terms, pinned'
					WHEN d.state = 'active' AND d.ambiguous THEN '2 terms, active, only beside another by the model'
					WHEN d.state = 'active' THEN '1 terms, active' WHEN d.state = 'blocked' THEN '4 terms, blocked by a person'
					WHEN d.state = 'expired' THEN '6 terms, expired' ELSE '5 terms, new' END AS kind,
				d.compared_at, d.away_posts, d.away_accounts, d.times, d.everyday, d.everyday_out
			FROM analysis.discovered_keywords d WHERE d.state <> 'rejected'
			UNION ALL
			SELECT CASE WHEN v.ambiguous THEN '8 variants, only beside another by the model' ELSE '7 variants' END,
				v.compared_at, v.away_posts, v.away_accounts, v.times, v.everyday, v.everyday_out
			FROM analysis.keyword_variants v JOIN analysis.keywords k ON k.keyword_id = v.keyword_id
			WHERE k.listed AND v.last_version = k.version),
		x AS (SELECT *, compared_at IS NOT NULL AND (away_posts < $1 OR away_accounts < $2) AS few FROM w)
		SELECT substr(kind, 3), count(*), count(compared_at), count(*) FILTER (WHERE few), count(*) FILTER (WHERE everyday),
			count(*) FILTER (WHERE everyday_out), `+comparedBands+`
		FROM x GROUP BY kind ORDER BY kind`, minPosts, minAccounts)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ComparedCount, error) {
		var c ComparedCount
		b := &c.Bands
		err := r.Scan(&c.Kind, &c.Words, &c.Compared, &c.TooFew, &c.Everyday, &c.Out, &b[0], &b[1], &b[2], &b[3], &b[4], &b[5])
		return c, err
	})
}

const comparedBands = `count(*) FILTER (WHERE NOT few AND times < 1), count(*) FILTER (WHERE NOT few AND times >= 1 AND times < 2),
	count(*) FILTER (WHERE NOT few AND times >= 2 AND times < 3), count(*) FILTER (WHERE NOT few AND times >= 3 AND times < 5),
	count(*) FILTER (WHERE NOT few AND times >= 5 AND times < 10), count(*) FILTER (WHERE NOT few AND times >= 10)`
