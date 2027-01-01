// Package marks measures readings of comments against a person's ("sb-analysis
// marks"): which comments the person gets, what the page's marks say, and how
// far readings agree with them.
package marks

import (
	"fmt"
	"math"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Why a comment is among those a person marks.
const (
	DrawnPlain   = "plain" // by chance
	DrawnJoking  = "joking"
	DrawnTurning = "turning"
	DrawnAsking  = "asking"
	DrawnShort   = "short"
)

// hardKinds are the wordings that models may read differently.
var hardKinds = []string{DrawnJoking, DrawnTurning, DrawnAsking, DrawnShort}

var (
	laughs = regexp.MustCompile(`[😂🤣😹😆😅🙃😏🤡]|هه+ه|(?i:haha|\blo+l\b)`)
	turns  = regexp.MustCompile(`(^|\s)و?(بس|لكن|لاكن|رغم|(?i:but|however))(\s|$)`)
	asks   = regexp.MustCompile(`[?؟]|الله يرحم|انا لله|البقاء لله`)
)

// Hard says by its wording alone why models may read a comment differently:
// it laughs (often sarcasm), turns ("but": often two moods), asks or mourns
// (often neutral), or has at most three words. "" is none of these. No
// model's answer goes into it, or that model would be measured on comments
// picked by its own mistakes.
func Hard(text string) string {
	norm := textnorm.Normalize(text)
	words := len(textnorm.Tokens(norm))
	switch {
	case words == 0: // only emoji: everybody reads those
		return ""
	case laughs.MatchString(text):
		return DrawnJoking
	case words > 3 && turns.MatchString(norm):
		return DrawnTurning
	case asks.MatchString(text) || asks.MatchString(norm):
		return DrawnAsking
	case words <= 3:
		return DrawnShort
	}
	return ""
}

// Drawn is a comment for a person to mark.
type Drawn struct {
	Item core.Item
	Why  string
}

// Draw picks each comments of every platform from a pool in random
// order: half of them plain, by chance, the others hard ones, as many of each
// kind as there are. What is missing of these is made up by chance too.
func Draw(pool []core.Item, each int) []Drawn {
	var platforms []string
	of := map[string][]core.Item{}
	type key struct{ thread, parent, hash string }
	seen := map[key]bool{}
	for _, it := range pool {
		// The same words twice under a post have one answer.
		k := key{it.ThreadID, it.ParentID, string(it.InputHash())}
		if it.Kind == core.KindPost || seen[k] {
			continue
		}
		seen[k] = true
		if of[it.Platform] == nil {
			platforms = append(platforms, it.Platform)
		}
		of[it.Platform] = append(of[it.Platform], it)
	}
	slices.Sort(platforms)
	var out []Drawn
	for _, p := range platforms {
		items := of[p]
		plain := min((each+1)/2, len(items))
		for _, it := range items[:plain] {
			out = append(out, Drawn{it, DrawnPlain})
		}
		kinds := map[string][]core.Item{}
		var rest []core.Item
		for _, it := range items[plain:] {
			if k := Hard(it.Text); k != "" {
				kinds[k] = append(kinds[k], it)
			} else {
				rest = append(rest, it)
			}
		}
		left := each - plain
		for more := true; more && left > 0; {
			more = false
			for _, k := range hardKinds {
				if left > 0 && len(kinds[k]) > 0 {
					out = append(out, Drawn{kinds[k][0], k})
					kinds[k], left, more = kinds[k][1:], left-1, true
				}
			}
		}
		for _, it := range rest[:min(left, len(rest))] {
			out = append(out, Drawn{it, DrawnPlain})
		}
	}
	return out
}

// Card is one card of the marks page: the comment's number in the run, and
// whether it was there before.
type Card struct {
	Place int
	Again bool
}

// Cards are the cards of a page with the comments 1 to n, in their order:
// the last ones hold twice comments of the first half once more, among those
// that are new, so a person's second word doesn't follow from the first.
func Cards(n, twice int) []Card {
	half := n / 2
	twice = min(twice, half)
	out := make([]Card, 0, n+twice)
	for i := range n {
		out = append(out, Card{Place: i + 1})
	}
	rnd := rand.New(rand.NewPCG(uint64(n), uint64(twice))) // #nosec G404 G115 -- an order, always the same one
	for _, i := range rnd.Perm(half)[:twice] {
		out = append(out, Card{Place: i + 1, Again: true})
	}
	// At least a tenth of the page lies between the two.
	late := out[min(len(out), half+n/10):]
	rnd.Shuffle(len(late), func(i, j int) { late[i], late[j] = late[j], late[i] })
	return out
}

// Unclear is a person's word for a mood that can't be told.
const Unclear = "unclear"

// Mark is what a person said of a comment.
type Mark struct {
	Mood                      string
	Advertising, Spam, Insult bool
	// Hate is against a group; Names: the comment names someone or something.
	// nil: the person wasn't asked, or left it open.
	Hate, Sarcasm, Names *bool
}

var moods = map[byte]string{'p': "positive", 'n': "negative", 'o': "neutral", 'u': Unclear}

// Parse reads marks as the page writes them, such as
// "1p 2nai 3o 4u": a card's number, the mood (positive, negative, o for
// neutral, unclear), then a, s and i for advertising, spam and an insult.
// Where hate, sarcasm and names were asked too, h and r say the first two,
// and m that the comment names someone or something, k that it doesn't: "5nhm".
// One of these four says that hate and sarcasm were asked.
func Parse(words []string) (map[int]Mark, error) {
	out := map[int]Mark{}
	for _, w := range words {
		bad := fmt.Errorf("%.20q isn't a mark: a card's number, then p, n, o or u, then a, s, i, h or r where it applies, then m or k", w)
		i := strings.IndexFunc(w, func(r rune) bool { return r < '0' || r > '9' })
		if i < 1 {
			return nil, bad
		}
		n, err := strconv.Atoi(w[:i])
		m := Mark{Mood: moods[w[i]]}
		if err != nil || n < 1 || m.Mood == "" {
			return nil, bad
		}
		var hate, sarcasm, names, none bool
		for _, f := range w[i+1:] {
			of := map[rune]*bool{'a': &m.Advertising, 's': &m.Spam, 'i': &m.Insult, 'h': &hate, 'r': &sarcasm, 'm': &names, 'k': &none}[f]
			if of == nil || *of {
				return nil, bad
			}
			*of = true
		}
		if names && none {
			return nil, bad
		}
		if hate || sarcasm || names || none {
			m.Hate, m.Sarcasm = &hate, &sarcasm
		}
		if names || none {
			m.Names = &names
		}
		if _, twice := out[n]; twice {
			return nil, fmt.Errorf("card %d has two marks", n)
		}
		out[n] = m
	}
	return out, nil
}

// Same is how often a reading was right, of those marked.
type Same struct{ Right, Of int }

// Add counts one more.
func (s *Same) Add(right bool) {
	s.Of++
	if right {
		s.Right++
	}
}

// String is the share in %, and the range it lies in 19 times of 20.
func (s Same) String() string {
	if s.Of == 0 {
		return "-"
	}
	lo, hi := s.Range()
	return fmt.Sprintf("%.0f (%.0f-%.0f)", 100*float64(s.Right)/float64(s.Of), 100*lo, 100*hi)
}

// Range is Wilson's range of the share, 19 times of 20.
func (s Same) Range() (lo, hi float64) {
	const z = 1.96
	n, p := float64(s.Of), float64(s.Right)/float64(s.Of)
	mid, half := (p+z*z/(2*n))/(1+z*z/n), z*math.Sqrt(p*(1-p)/n+z*z/(4*n*n))/(1+z*z/n)
	return max(0, mid-half), min(1, mid+half)
}

// Beside compares two readings of the same comments: Won is where only the
// second was right, Lost where only the first.
type Beside struct{ Won, Lost, Of int }

// Add counts one comment.
func (b *Beside) Add(first, second bool) {
	b.Of++
	switch {
	case second && !first:
		b.Won++
	case first && !second:
		b.Lost++
	}
}

// Points is by how many of 100 comments the second reads more right than the
// first, and the margin it has 19 times of 20.
func (b Beside) Points() (diff, margin float64) {
	if b.Of == 0 {
		return 0, 0
	}
	n := float64(b.Of)
	d := float64(b.Won-b.Lost) / n
	return 100 * d, 196 * math.Sqrt(max(0, float64(b.Won+b.Lost)/n-d*d)/n)
}
