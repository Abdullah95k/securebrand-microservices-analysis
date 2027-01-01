package places

import (
	"cmp"
	"context"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
)

// Card is one account of a person's check: what its record says, the place our
// rules give it, and the sign that decided. It holds personal data: it goes on
// the reader's page and nowhere else.
type Card struct {
	Platform string // its code
	Link     string // its page at the platform
	Profile  location.Profile
	Place    location.Result
	Sign     location.Sign
}

// signKey is a sign on one platform.
type signKey struct {
	platform string
	sign     location.Sign
}

// Sample draws accounts at random for a person's check, while it goes through
// all of them.
type Sample struct {
	lists *location.Lists
	rnd   *rand.Rand
	most  int // of a sign on a platform, kept to draw from
	// Accounts are those with a whole record, Known those with a place.
	Accounts, Known int
	// Named are those whose platform names their country, Unread how often each
	// name of a country came that our list doesn't know.
	Named  int
	Unread map[string]int
	// Found is how many places each sign decided.
	Found map[location.Sign]int
	found map[signKey]int
	kept  map[signKey][]Card
}

// NewSample starts a sample. The same seed over the same accounts gives the
// same one.
func NewSample(lists *location.Lists, seed uint64, most int) *Sample {
	return &Sample{lists: lists, rnd: rand.New(rand.NewPCG(seed, seed)), most: most, // #nosec G404 -- a draw, not a secret
		Unread: map[string]int{}, Found: map[location.Sign]int{}, found: map[signKey]int{}, kept: map[signKey][]Card{}}
}

// Add looks at an account. One known by partial records only, a commenter's
// handle and name, is left out.
func (s *Sample) Add(m *contentv1.Account) {
	if m.GetEnvelope().GetPartial() {
		return
	}
	s.Accounts++
	p := adapter.LocationProfile(m)
	if name := strings.TrimSpace(cmp.Or(p.StatedCountry, p.StatedCountryCode)); name != "" {
		s.Named++
		if !s.lists.CountryKnown(p) {
			s.Unread[name]++
		}
	}
	place, sign := s.lists.Explain(p)
	if sign == "" {
		return
	}
	s.Known++
	s.Found[sign]++
	k := signKey{m.GetEnvelope().GetPlatform(), sign}
	s.found[k]++
	c := Card{Platform: k.platform, Link: m.GetUrl(), Profile: p, Place: place, Sign: sign}
	if len(s.kept[k]) < s.most {
		s.kept[k] = append(s.kept[k], c)
	} else if i := s.rnd.IntN(s.found[k]); i < s.most {
		s.kept[k][i] = c
	}
}

// Draw gives up to n cards, in no order: half of them by the signs no person
// has checked yet, half by the others; with only, all by those signs. Of each sign at least a few where there
// are any, so that each can be judged, the rest as often as the signs occur;
// the platforms take turns. What one half lacks, the other doesn't fill.
func (s *Sample) Draw(n, few int, only ...location.Sign) []Card {
	var old, unchecked []location.Sign
	for _, x := range location.Signs {
		if x.Sign.Unchecked() {
			unchecked = append(unchecked, x.Sign)
		} else {
			old = append(old, x.Sign)
		}
	}
	var out []Card
	if len(only) > 0 {
		out = s.pick(only, n, few)
	} else {
		out = append(s.pick(old, n-n/2, few), s.pick(unchecked, n/2, few)...)
	}
	s.rnd.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

func (s *Sample) pick(signs []location.Sign, n, few int) []Card {
	var out []Card
	took := map[string]int{} // by platform
	take := func(k signKey) {
		i := s.rnd.IntN(len(s.kept[k]))
		out = append(out, s.kept[k][i])
		s.kept[k] = slices.Delete(s.kept[k], i, i+1)
		took[k.platform]++
	}
	// turn gives the platforms, those with the fewest cards so far first.
	turn := func() []string {
		ps := slices.Clone(platforms)
		s.rnd.Shuffle(len(ps), func(i, j int) { ps[i], ps[j] = ps[j], ps[i] })
		slices.SortStableFunc(ps, func(a, b string) int { return took[a] - took[b] })
		return ps
	}
	for range few {
		for _, sign := range signs {
			for _, p := range turn() {
				if k := (signKey{p, sign}); len(s.kept[k]) > 0 && len(out) < n {
					take(k)
					break
				}
			}
		}
	}
	for len(out) < n {
		drawn := false
		for _, p := range turn() {
			total := 0
			for _, sign := range signs {
				if k := (signKey{p, sign}); len(s.kept[k]) > 0 {
					total += s.found[k]
				}
			}
			if total == 0 {
				continue
			}
			at := s.rnd.IntN(total)
			for _, sign := range signs {
				k := signKey{p, sign}
				if len(s.kept[k]) == 0 {
					continue
				}
				if at -= s.found[k]; at < 0 {
					take(k)
					break
				}
			}
			drawn = true
			break
		}
		if !drawn {
			break
		}
	}
	return out
}

// walkAccounts is how many accounts Walk holds at a time, walkWait how long it
// waits when an hour's rows are used up (a test lowers them).
var (
	walkAccounts = 10_000
	walkWait     = 5 * time.Minute
)

// Walk goes through every account's newest record once, at no more than a
// number of rows an hour. It gives how many records couldn't be read.
func Walk(ctx context.Context, db Archive, rowsPerHour uint64, each func(*contentv1.Account)) (unreadable int, err error) {
	var hour archive.Hour
	for _, platform := range platforms {
		for after, more := "", true; more; {
			var page []*contentv1.Account
			var p archive.AccountPage
			ok, err := hour.Ask(time.Now(), rowsPerHour, func(rows uint64, read *atomic.Uint64) (err error) {
				page = page[:0]
				p, err = db.Accounts(ctx, platform, after, walkAccounts, rows, read, func(m *contentv1.Account) error {
					page = append(page, m)
					return nil
				})
				return err
			})
			if err != nil {
				return unreadable, err
			}
			if !ok {
				select {
				case <-ctx.Done():
					return unreadable, ctx.Err()
				case <-time.After(walkWait):
				}
				continue
			}
			unreadable += p.Unreadable
			for _, m := range page {
				each(m)
			}
			after, more = p.Last, p.Last != ""
		}
	}
	return unreadable, nil
}
