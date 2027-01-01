package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"html/template"
	"io"
	"math"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/places"
)

const placesUsage = `usage: sb-analysis places sheet [--cards 200] [--few 8] [--signs handle,flag] [--seed 1] [--rows-per-hour 200000000] > places.html
       sb-analysis places score "places-1 handle=1243:17+1+2 bio=5210:24+0+1"`

// placesBar: of a sign's places, so many of 100 must be right.
const placesBar = 95

// placesCmd is a person's check of the places our rules give accounts (owner
// D-101, D-201; docs/runbooks/analysis.md "Account location"). sheet reads the
// platform's ClickHouse with the login of the environment and writes nothing
// but the page, which holds account details: only on standard output. score
// needs neither.
func placesCmd(args []string) error {
	if len(args) == 0 || !slices.Contains([]string{"sheet", "score"}, args[0]) {
		return errors.New(placesUsage)
	}
	if args[0] == "score" {
		return placesScore(os.Stdout, strings.Join(args[1:], " "))
	}
	fs := flag.NewFlagSet("places sheet", flag.ExitOnError)
	cards := fs.Int("cards", 200, "accounts on the page")
	few := fs.Int("few", 8, "of each sign at least so many, where there are")
	signs := fs.String("signs", "", "only accounts placed by these signs, with a comma between them")
	seed := fs.Uint64("seed", 1, "another seed draws other accounts")
	rows := fs.Uint64("rows-per-hour", places.RowsPerHour, "the most rows read in an hour; it waits when they are used up")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *cards < 2 || *cards > 500 || *few < 0 || *rows < 1_000_000 || fs.NArg() > 0 {
		return errors.New("places sheet: --cards 2 to 500, --few 0 or more, --rows-per-hour at least 1000000\n" + placesUsage)
	}
	only, err := placesSigns(*signs)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	c, err := archive.ConfigFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	c.Limits = archive.LiveLimits
	db, err := archive.Open(ctx, c, "sb-analysis-places")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	lists, err := location.Default()
	if err != nil {
		return err
	}
	return placesSheet(ctx, db, lists, places.NewSample(lists, *seed, *cards), *cards, *few, only, *rows, os.Stdout, os.Stderr)
}

// placesSigns reads the signs to draw from; none means all.
func placesSigns(list string) ([]location.Sign, error) {
	var out []location.Sign
	for _, s := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' }) {
		if !knownSign(location.Sign(s)) {
			return nil, fmt.Errorf("places sheet: %.20q isn't a sign", s)
		}
		if !slices.Contains(out, location.Sign(s)) {
			out = append(out, location.Sign(s))
		}
	}
	return out, nil
}

func knownSign(sign location.Sign) bool {
	for _, x := range location.Signs {
		if x.Sign == sign {
			return true
		}
	}
	return false
}

// placesSheet draws the accounts and writes the page to w, and counts to log.
func placesSheet(ctx context.Context, db places.Archive, lists *location.Lists, s *places.Sample, cards, few int, only []location.Sign, rows uint64, w, log io.Writer) error {
	unreadable, err := places.Walk(ctx, db, rows, s.Add)
	if err != nil {
		return err
	}
	drawn := s.Draw(cards, few, only...)
	if len(drawn) == 0 {
		return errors.New("places sheet: no account with a place: no page made")
	}
	if err := placesPage(w, lists, s, drawn); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d accounts with a whole record, %d of them with a place; %d records couldn't be read.\n", s.Accounts, s.Known, unreadable)
	n, often := 0, []string{}
	for name, c := range s.Unread {
		n += c
		if c >= 5 { // a country, not something an account wrote
			often = append(often, fmt.Sprintf("%.40q %d", name, c))
		}
	}
	slices.Sort(often)
	fmt.Fprintf(&b, "%d accounts have a country from their platform; our list doesn't know %d of them%s.\n", s.Named, n,
		map[bool]string{true: ": " + strings.Join(often[:min(20, len(often))], ", ")}[len(often) > 0])
	on := map[location.Sign]int{}
	for _, c := range drawn {
		on[c.Sign]++
	}
	fmt.Fprintf(&b, "\n  %-11s %9s %8s\n", "sign", "accounts", "on page")
	for _, x := range location.Signs {
		fmt.Fprintf(&b, "  %-11s %9d %8d%s\n", x.Sign, s.Found[x.Sign], on[x.Sign], map[bool]string{true: "  new"}[x.Sign.Unchecked()])
	}
	fmt.Fprintf(&b, "\n%d accounts on the page. It holds account details: keep it on this computer, out of chats and git, and delete it once the line is sent.\n", len(drawn))
	_, err = io.WriteString(log, b.String())
	return err
}

//go:embed places_sheet.html
var placesSheetHTML string

//go:embed places_sheet.css
var placesSheetCSS string

//go:embed places_sheet.js
var placesSheetJS string

var placesTemplate = template.Must(template.New("places").Parse(placesSheetHTML))

// placesPage writes the page on which a person says which places are right: one
// file that needs nothing from the network.
func placesPage(w io.Writer, lists *location.Lists, s *places.Sample, drawn []places.Card) error {
	type card struct {
		N                   int
		Platform, Link      string
		P                   location.Profile
		Shown, Place, Means string
		Sign                location.Sign
	}
	sites := map[string]string{"fb": "Facebook", "ig": "Instagram", "tt": "TikTok", "yt": "YouTube"}
	means := map[location.Sign]string{}
	var found []string
	for _, x := range location.Signs {
		means[x.Sign] = x.Means
		if n := s.Found[x.Sign]; n > 0 {
			found = append(found, fmt.Sprintf("%s=%d", x.Sign, n))
		}
	}
	h := fnv.New32a()
	cards := make([]card, 0, len(drawn))
	for i, c := range drawn {
		_, _ = fmt.Fprintln(h, c.Platform, c.Link, c.Profile.Handle, c.Sign)
		if !strings.HasPrefix(c.Link, "https://") {
			c.Link = ""
		}
		l := c.Profile.Location
		cards = append(cards, card{N: i + 1, Platform: sites[c.Platform], Link: c.Link, P: c.Profile, Sign: c.Sign, Means: means[c.Sign],
			Shown: joined(l.Name, l.City, l.Address, l.CountryCode), Place: placeName(lists, c.Place)})
	}
	return writePage(w, placesTemplate, logosSheetCSS+placesSheetCSS, placesSheetJS,
		map[string]any{"Cards": cards, "Minutes": (len(cards) + 3) / 4, "Found": strings.Join(found, " "), "Key": fmt.Sprintf("%08X", h.Sum32())})
}

// joined are the parts that say something, each once.
func joined(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return strings.Join(out, ", ")
}

// placeName writes a place from the small to the large: "Zubair, Basra
// governorate, Iraq".
func placeName(lists *location.Lists, r location.Result) string {
	gov := lists.Governorate(r.Subdivision)
	if gov != "" {
		gov += " governorate"
	}
	country := r.Country
	if c, err := language.ParseRegion(r.Country); err == nil {
		country = display.English.Regions().Name(c)
	}
	return joined(r.City, gov, country)
}

// placesMarks is what a person said of a sign's places.
type placesMarks struct{ found, right, wrong, unsure int }

func parsePlacesMarks(line string) (map[location.Sign]placesMarks, error) {
	words := strings.Fields(line)
	if len(words) < 2 {
		return nil, errors.New("places score: no marks given\n" + placesUsage)
	}
	if words[0] != "places-1" {
		return nil, fmt.Errorf("places score: %.12q isn't the beginning of this page's line (places-1)", words[0])
	}
	out := map[location.Sign]placesMarks{}
	for _, x := range words[1:] {
		bad := fmt.Errorf("places score: %.30q isn't a mark", x)
		name, rest, ok1 := strings.Cut(x, "=")
		found, rest, ok2 := strings.Cut(rest, ":")
		f := append([]string{found}, strings.Split(rest, "+")...)
		sign := location.Sign(name)
		if _, twice := out[sign]; !ok1 || !ok2 || !knownSign(sign) || twice || len(f) != 4 {
			return nil, bad
		}
		var n [4]int
		for i, s := range f {
			v, err := strconv.Atoi(s)
			if err != nil || v < 0 {
				return nil, bad
			}
			n[i] = v
		}
		if n[1]+n[2]+n[3] > n[0] {
			return nil, bad
		}
		out[sign] = placesMarks{found: n[0], right: n[1], wrong: n[2], unsure: n[3]}
	}
	return out, nil
}

// placesScore prints how many places are right by a person's marks, for each
// sign and for the old and the new ones together: counts only.
func placesScore(w io.Writer, line string) error {
	marks, err := parsePlacesMarks(line)
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Of 100 places, %d must be right. \"Can't tell\" isn't counted. Beside each share: where it lies 19 times in 20, by so few cards.\n", placesBar)
	for _, unchecked := range []bool{false, true} {
		fmt.Fprintf(&b, "\n%s\n  %-11s %9s %6s %6s %11s   %s\n", map[bool]string{false: "The signs from before", true: "The new signs"}[unchecked],
			"sign", "accounts", "right", "wrong", "can't tell", "right of 100")
		var of, right float64 // accounts, by the signs' shares
		for _, x := range location.Signs {
			m, ok := marks[x.Sign]
			if !ok || x.Sign.Unchecked() != unchecked {
				continue
			}
			n := m.right + m.wrong
			fmt.Fprintf(&b, "  %-11s %9d %6d %6d %11d   ", x.Sign, m.found, m.right, m.wrong, m.unsure)
			if n == 0 {
				b.WriteString("nothing to say\n")
				continue
			}
			share := float64(m.right) / float64(n)
			of, right = of+float64(m.found), right+share*float64(m.found)
			low, high := likely(m.right, n)
			fmt.Fprintf(&b, "%3.0f (%.0f to %.0f)%s\n", 100*share, 100*low, 100*high, map[bool]string{true: "  below"}[100*share < placesBar])
		}
		if of > 0 {
			fmt.Fprintf(&b, "  Together, each sign by its number of accounts: %.0f of 100.\n", 100*right/of)
		}
	}
	_, err = io.WriteString(w, b.String())
	return err
}

// likely is the range a share lies in 19 times of 20, by k of n (Wilson).
func likely(k, n int) (low, high float64) {
	const z = 1.96
	p, c := float64(k)/float64(n), z*z/float64(n)
	mid, half := (p+c/2)/(1+c), z*math.Sqrt(p*(1-p)/float64(n)+c/(4*float64(n)))/(1+c)
	return max(0, mid-half), min(1, mid+half)
}
