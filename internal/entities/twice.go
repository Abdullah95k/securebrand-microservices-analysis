package entities

import (
	"cmp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Named is an entity as a reading names it: with an ID, its name is the
// registry's; without one, the words of the text.
type Named struct{ ID, Name, Type string }

// Twice is what two readings of one text name: the past one, made at At, and
// this database's own.
type Twice struct {
	At        time.Time
	Text      string
	Past, Now []Named
}

// Compared counts what became of the IDs the past readings of texts read
// twice carry: named today by the same ID; by another ID of the same
// entity; without an ID, by a name that is the entity's; perhaps, as
// something else of its sort stands there unexplained; or not named.
type Compared struct {
	Texts, IDs                                 int
	Same, OtherID, Spelling, Perhaps, NotNamed int
	// Now counts today's names, with an ID or without; NowNew those where the
	// past named nothing of the sort (NowNewID: with an ID), NowPerhaps those
	// that stand where it named something else.
	Now, NowNew, NowNewID, NowPerhaps int
	// Unlike counts today's entities that stand where a past one stood, with
	// a name unlike it: they are left apart.
	Unlike int
	// Sure and Hints are the spellings learned, from at least pastSureSeen and
	// twiceHint texts; Once were found in one text only, and are left out.
	// Everyday words would have been sure, but mostly aren't the name.
	Sure, Hints, Once, Everyday int
}

const (
	twicePasses = 3
	// A name seen this often in an entity's place, and hardly ever in
	// another's, is one of its sure names; from twiceHint it can be a hint.
	twiceHint = 2
	// Two readings of a text differ in what they name at all, so a name may
	// stand where the past named nothing; but not mostly.
	twiceThere = 0.5
	// Today's entity in a past one's place is the same one when their names
	// are also this much alike.
	twiceAlike = 0.6
)

// twiceName is one name of today's readings, or one of today's IDs ("@id").
type twiceName struct {
	texts map[string]int
	// votes: how often it stood alone in an entity's place.
	votes map[string]int
	// other: alone in the place of a name the past knew no ID for. none: the
	// past named nothing of its sort. unlinked: when the past had the very
	// name, without an ID.
	other, none int
	unlinked    []time.Time
}

// LearnPast finds, in the texts read twice, the words the past entities are
// named by: a reading keeps only the registry's name of what it linked. Where
// the past reading has one entity and today's has one name in its place, the
// two are the same. It returns the entities with those spellings, and Today
// where one stands under another ID now; and how the readings compare.
func LearnPast(reg *Registry, past []PastEntity, pairs []Twice) ([]PastEntity, Compared) {
	past = slices.Clone(past)
	at := map[string]int{}
	resolved := map[string]string{} // a past ID -> today's, where it is known
	known := map[string]string{}    // today's name or "@id" -> the past ID it is
	theirs := map[string]bool{}     // today's IDs the past had too
	for i, p := range past {
		at[p.ID] = i
		past[i].Spellings = slices.Clone(p.Spellings)
		if e, ok := reg.Get(p.ID); ok {
			resolved[p.ID], theirs[e.ID] = e.ID, true
		}
	}
	type side struct {
		ids     []string // past IDs without a counterpart
		unknown int      // names without an ID, without one
		now     []string // today's names and IDs without one
	}
	// compare matches what is known, and gives the rest by sort.
	compare := func(tw Twice, matched func(id, now string), both func(now string)) map[string]*side {
		rest := map[string]*side{}
		of := func(typ string) *side {
			s := sortOf(typ)
			if rest[s] == nil {
				rest[s] = &side{}
			}
			return rest[s]
		}
		now := map[string]string{} // name or "@id" -> type
		for _, n := range tw.Now {
			if k := nowKey(reg, n); k != "" && n.Type != "person_private" {
				now[k] = n.Type
			}
		}
		seen := map[string]bool{}
		for _, p := range tw.Past {
			key := p.ID
			if key == "" {
				key = " " + textnorm.Normalize(p.Name)
			}
			if p.Type == "person_private" || seen[key] || key == " " {
				continue
			}
			seen[key] = true
			if p.ID == "" {
				if _, ok := now[key[1:]]; ok {
					delete(now, key[1:])
					both(key[1:])
				} else {
					of(p.Type).unknown++
				}
				continue
			}
			found := ""
			for k := range now {
				if k == "@"+resolved[p.ID] || known[k] == p.ID || k == textnorm.Normalize(p.Name) {
					// Its ID first, then the others in a fixed order.
					if found == "" || k == "@"+resolved[p.ID] || found != "@"+resolved[p.ID] && k < found {
						found = k
					}
				}
			}
			if found == "" {
				of(p.Type).ids = append(of(p.Type).ids, p.ID)
				continue
			}
			for k := range now {
				if k == found || known[k] == p.ID {
					delete(now, k)
				}
			}
			matched(p.ID, found)
		}
		for k, typ := range now {
			of(typ).now = append(of(typ).now, k)
		}
		return rest
	}
	once := 0
	for range twicePasses {
		once = 0
		names := map[string]*twiceName{}
		get := func(k string) *twiceName {
			if names[k] == nil {
				names[k] = &twiceName{texts: map[string]int{}, votes: map[string]int{}}
			}
			return names[k]
		}
		for _, tw := range pairs {
			rest := compare(tw, func(string, string) {}, func(k string) { get(k).unlinked = append(get(k).unlinked, tw.At) })
			for _, s := range rest {
				for _, k := range s.now {
					switch there := len(s.ids) + s.unknown; {
					case there == 0:
						get(k).none++
					case there == 1 && len(s.now) == 1 && len(s.ids) == 1:
						get(k).votes[s.ids[0]]++
					case there == 1 && len(s.now) == 1:
						get(k).other++
					}
				}
			}
			for _, n := range tw.Now {
				if k := nowKey(reg, n); names[k] != nil {
					names[k].texts[strings.TrimSpace(n.Name)]++
				}
			}
		}
		type lead struct {
			name, best string
			votes      int
		}
		var leads []lead
		for k, n := range names {
			l := lead{name: k}
			for id, v := range n.votes {
				if v > l.votes || v == l.votes && id < l.best {
					l.best, l.votes = id, v
				}
			}
			if _, ok := at[l.best]; !ok || known[k] != "" {
				continue
			} else if l.votes >= twiceHint {
				leads = append(leads, l)
			} else if k[0] != '@' {
				once++
			}
		}
		slices.SortFunc(leads, func(a, b lead) int { return cmp.Or(cmp.Compare(b.votes, a.votes), cmp.Compare(a.name, b.name)) })
		learned := false
		for _, l := range leads {
			k, best, votes, n, i := l.name, l.best, l.votes, names[l.name], at[l.best]
			// What else stood in its place by chance is scattered; a word that
			// two are named by has one strong rival.
			all, rival := n.other, n.other
			for id, v := range n.votes {
				if all += v; id != best {
					rival = max(rival, v)
				}
			}
			unlinked := 0
			for _, t := range n.unlinked {
				if !t.Before(past[i].First) {
					unlinked++
				}
			}
			all, rival = all+unlinked, votes+max(rival, unlinked)
			if float64(votes) >= twiceThere*float64(all) && float64(votes) >= twiceThere*float64(rival+n.none) {
				all = rival
			} else {
				all += n.none
			}
			sp := PastSpelling{Text: mostText(n.texts), Linked: votes, All: all}
			if id, ok := strings.CutPrefix(k, "@"); ok {
				if e, _ := reg.Get(id); e == nil || theirs[id] || !sp.sure() {
					continue
				} else if past[i].Today == "" && resolved[best] == "" && alike(e, past[i]) {
					past[i].Today = id
				} else {
					past[i].Unlike = append(past[i].Unlike, id)
				}
				known[k], learned = best, true
				continue
			}
			sps := slices.DeleteFunc(past[i].Spellings, func(s PastSpelling) bool { return s.learned && textnorm.Normalize(s.Text) == k })
			sp.learned = true
			past[i].Spellings = append(sps, sp)
			if sp.sure() {
				known[k], learned = best, true
			}
		}
		if !learned {
			break
		}
	}
	countMeant(past, pairs)
	c := Compared{Texts: len(pairs), Once: once}
	for _, p := range past {
		c.Unlike += len(p.Unlike)
		for _, s := range p.Spellings {
			switch {
			case !s.learned:
			case s.sure():
				c.Sure++
			case s.hint():
				c.Hints++
			}
			if s.learned && !s.sure() && (PastSpelling{Linked: s.Linked, All: s.All}).sure() {
				c.Everyday++
			}
		}
	}
	for _, tw := range pairs {
		rest := compare(tw, func(id, now string) {
			c.IDs++
			switch {
			case now == "@"+resolved[id]:
				c.Same++
			case now[0] == '@':
				c.OtherID++
			default:
				c.Spelling++
			}
			c.Now++
		}, func(string) { c.Now++ })
		for _, s := range rest {
			c.IDs, c.Now = c.IDs+len(s.ids), c.Now+len(s.now)
			if len(s.now) > 0 {
				c.Perhaps += min(len(s.ids), len(s.now))
				c.NotNamed += max(0, len(s.ids)-len(s.now))
			} else {
				c.NotNamed += len(s.ids)
			}
			if len(s.ids)+s.unknown > 0 {
				c.NowPerhaps += len(s.now)
				continue
			}
			for _, k := range s.now {
				c.NowNew++
				if k[0] == '@' {
					c.NowNewID++
				}
			}
		}
	}
	return past, c
}

// countMeant counts, for each spelling learned, the texts it stands in, found
// as Find does, and those of them where a reading names the entity or the
// very word.
func countMeant(past []PastEntity, pairs []Twice) {
	type of struct{ entity, spelling int }
	words, longest := map[string][]of{}, 0
	for i, p := range past {
		for j, s := range p.Spellings {
			if norm := textnorm.Normalize(s.Text); s.learned {
				words[norm] = append(words[norm], of{i, j})
				longest = max(longest, len(strings.Fields(norm)))
			}
		}
	}
	for _, tw := range pairs {
		toks := textnorm.Tokens(textnorm.Normalize(tw.Text))
		found := map[string]bool{}
		for i := range toks {
			for _, key := range []string{toks[i], textnorm.StripClitic(toks[i])} {
				for n := 1; key != "" && n <= longest && i+n <= len(toks); n++ {
					if n > 1 {
						key += " " + toks[i+n-1]
					}
					if words[key] != nil {
						found[key] = true
					}
				}
			}
		}
		for key := range found {
			for _, o := range words[key] {
				id, s := past[o.entity].ID, &past[o.entity].Spellings[o.spelling]
				s.texts++
				if slices.ContainsFunc(tw.Past, func(n Named) bool { return n.ID == id }) ||
					slices.ContainsFunc(tw.Now, func(n Named) bool { return n.ID == id || textnorm.Normalize(n.Name) == key }) {
					s.meant++
				}
			}
		}
	}
}

// nowKey is what today's reading names: "@" and the ID, or the name.
func nowKey(reg *Registry, n Named) string {
	if n.ID == "" {
		return textnorm.Normalize(n.Name)
	}
	if e, ok := reg.Get(n.ID); ok {
		return "@" + e.ID
	}
	return "@" + n.ID
}

// sortOf is the group of types one entity can be given: see sameSort.
func sortOf(typ string) string {
	if sameSort(typ, "brand") {
		return "brand"
	}
	return typ
}

// alike reports whether today's entity and a past one have similar names, by
// the words of the shorter, the long ones counting more ("FC", "of").
func alike(e *Entity, p PastEntity) bool {
	words := func(s string) []string {
		return textnorm.Tokens(textnorm.Normalize(strings.ReplaceAll(s, "-", " ")))
	}
	names := []string{p.ID}
	for _, s := range p.Spellings {
		if s.sure() {
			names = append(names, s.Text)
		}
	}
	for _, a := range []string{e.ID, e.Name, e.NameAR} {
		for _, b := range names {
			short, long := words(a), words(b)
			if len(short) > len(long) {
				short, long = long, short
			}
			sum, letters := 0.0, 0.0
			for _, w := range short {
				best := 0.0
				for _, v := range long {
					best = max(best, textnorm.Similarity(w, v))
				}
				n := float64(utf8.RuneCountInString(w))
				sum, letters = sum+best*n, letters+n
			}
			if letters > 0 && sum >= twiceAlike*letters {
				return true
			}
		}
	}
	return false
}

func mostText(counts map[string]int) string {
	best := ""
	for k, n := range counts {
		if m := counts[best]; best == "" || n > m || n == m && k < best {
			best = k
		}
	}
	return best
}
