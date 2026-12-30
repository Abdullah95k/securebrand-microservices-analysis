package main

import (
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"html/template"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/logos"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/s3x"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const logosUsage = `usage: sb-analysis logos run --run r [--any 50] [--pages 7] [--per-page 10]
       sb-analysis logos report --run r
       sb-analysis logos sheet --run r > logos.html
       sb-analysis logos score --run r "CODE 1+0 2.1.3+1 g1s g2m"
       sb-analysis logos clear --run r`

// logosMost: a test looks at no more of our pictures than this.
const logosMost = 500

// What the page asks about.
const (
	logoPagePictures = 70
	logoPageGroups   = 30
	logoGroupCrops   = 12
)

// logosCmd is the test of the logo finder on our own server
// (docs/design/logos.md). It writes to the test's own tables only. Counts
// only, except sheet: it prints pictures, as the reader's page, and only on
// standard output.
func logosCmd(args []string) error {
	if len(args) == 0 || !slices.Contains([]string{"run", "report", "sheet", "score", "clear"}, args[0]) {
		return errors.New(logosUsage)
	}
	fs := flag.NewFlagSet("logos "+args[0], flag.ExitOnError)
	run := fs.String("run", "", "the test's name: the same name goes on where it stopped, a new one draws new pictures")
	needRun := func() error {
		if *run == "" {
			return errors.New("--run names the test\n" + logosUsage)
		}
		return nil
	}
	if args[0] == "run" {
		return logosRun(args[1:], fs, run, needRun)
	}
	line := fs.Float64("line", 0.65, "how alike the places of one group are at least, on average")
	open := openStore(fs, args[1:])
	if err := needRun(); err != nil {
		return err
	}
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	ctx := context.Background()
	if args[0] == "clear" {
		n, err := st.ClearLogoTrial(ctx, *run)
		if err == nil {
			fmt.Printf("Test %q cleared: %d pictures of it, with their copies, places and fingerprints. The pictures themselves are untouched.\n", *run, n)
		}
		return err
	}
	t, err := loadLogoTrial(ctx, st, *run, float32(*line))
	if err != nil {
		return err
	}
	switch args[0] {
	case "sheet":
		n, g, err := t.page(os.Stdout)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "%d pictures and %d groups on the page. It holds pictures of people: keep it on this computer, out of chats and git, and delete it once the marks are sent.\n", n, g)
		return nil
	case "score":
		return t.score(os.Stdout, strings.Join(fs.Args(), " "))
	}
	return t.report(os.Stdout)
}

func logosRun(args []string, fs *flag.FlagSet, run *string, needRun func() error) error {
	c := app.LogoTrial{Copies: logoPagePictures}
	fs.IntVar(&c.Sample.Any, "any", 50, "pictures of each platform, at random")
	fs.IntVar(&c.Sample.Pages, "pages", 7, "pages of each platform with several pictures each, to see whether their logos come together")
	fs.IntVar(&c.Sample.PerPage, "per-page", 10, "pictures of each such page")
	fs.Uint64Var(&c.Sample.Seed, "seed", 1, "another seed draws other pictures")
	days := fs.Int("days", 3, "pictures announced in the last days")
	quiet := fs.String("quiet", "03:30-09:00", "it rests from when to when, in the service's time zone (empty: never)")
	url := fs.String("url", "http://127.0.0.1:8080", "the logo finder (deploy/logos/server.py)")
	fs.DurationVar(&c.Wait, "wait", 3*time.Minute, "how long the server may take to start, or to come back")
	return withApp("logos run", args, fs, func(ctx context.Context, a *app.App) error {
		if err := needRun(); err != nil {
			return err
		}
		s := c.Sample
		if s.Any < 0 || s.Pages < 0 || s.PerPage < 1 || *days < 1 {
			return errors.New("logos run: --any and --pages 0 or more, --per-page and --days at least 1")
		}
		// Four platforms.
		if n := 4 * (s.Any + s.Pages*s.PerPage); n > logosMost {
			return fmt.Errorf("logos run: that is up to %d pictures, more than the %d agreed", n, logosMost)
		}
		var err error
		if c.QuietFrom, c.QuietTo, err = parseQuiet(*quiet); err != nil {
			return err
		}
		m := a.Cfg.S3
		s3, err := s3x.Open(ctx, m.Endpoint, m.AccessKey, m.SecretKey, m.Region, m.UseSSL)
		if err != nil {
			return err
		}
		c.Run, c.Sample.Since = *run, time.Now().Add(-time.Duration(*days)*24*time.Hour)
		c.Files = media.MinioObjects{Client: s3}
		c.Server = &logos.Client{URL: *url, HTTP: &http.Client{Timeout: 5 * time.Minute}}
		if err := a.TryLogos(ctx, c); err != nil {
			return err
		}
		t, err := loadLogoTrial(ctx, a.Store, *run, 0.65)
		if err != nil {
			return err
		}
		return t.report(os.Stdout)
	})
}

// parseQuiet reads "03:30-09:00" as minutes of the day.
func parseQuiet(s string) (from, to int, err error) {
	if s == "" {
		return 0, 0, nil
	}
	a, b, ok := strings.Cut(s, "-")
	f, err1 := time.Parse("15:04", strings.TrimSpace(a))
	t, err2 := time.Parse("15:04", strings.TrimSpace(b))
	if !ok || err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("logos run: --quiet %q isn't like 03:30-09:00", s)
	}
	return f.Hour()*60 + f.Minute(), t.Hour()*60 + t.Minute(), nil
}

// logoTrial is a run's result.
type logoTrial struct {
	run    string
	pics   []store.LogoPicture
	places []store.LogoPlace
	read   map[int]int
	// groups: of the places, by their index, those over several pictures;
	// most pictures first.
	groups [][]int
	line   float32
	alone  int // places in no such group
}

func loadLogoTrial(ctx context.Context, st *store.Store, run string, line float32) (*logoTrial, error) {
	t := &logoTrial{run: run, line: line}
	var err error
	if t.pics, err = st.LogoPictures(ctx, run); err != nil {
		return nil, err
	}
	if len(t.pics) == 0 {
		return nil, fmt.Errorf("no logo test %q", run)
	}
	if t.places, err = st.LogoPlaces(ctx, run); err != nil {
		return nil, err
	}
	if t.read, err = st.ReadLogos(ctx, run); err != nil {
		return nil, err
	}
	vs := make([][]float32, len(t.places))
	for i, p := range t.places {
		vs[i] = p.Vector
	}
	for _, g := range logos.Group(vs, line) {
		if t.over(g) < 2 {
			t.alone += len(g)
			continue
		}
		t.groups = append(t.groups, g)
	}
	slices.SortStableFunc(t.groups, func(a, b []int) int { return t.over(b) - t.over(a) })
	return t, nil
}

// over is how many pictures a group's places are from.
func (t *logoTrial) over(g []int) int {
	seen := map[int]bool{}
	for _, i := range g {
		seen[t.places[i].Picture] = true
	}
	return len(seen)
}

// of lists a picture's places, the surest first.
func (t *logoTrial) of(number int) []store.LogoPlace {
	var out []store.LogoPlace
	for _, p := range t.places {
		if p.Picture == number {
			out = append(out, p)
		}
	}
	return out
}

// shown are the pictures on the page.
func (t *logoTrial) shown() []store.LogoPicture {
	var out []store.LogoPicture
	for _, p := range t.pics {
		if p.State == "done" && p.Copy != nil && len(out) < logoPagePictures {
			out = append(out, p)
		}
	}
	return out
}

// asked are the groups on the page.
func (t *logoTrial) asked() [][]int { return t.groups[:min(len(t.groups), logoPageGroups)] }

// logoLines: how sure the finder must be, in the tables.
var logoLines = []float32{0.06, 0.08, 0.10, 0.15, 0.20, 0.30}

// report prints counts only.
func (t *logoTrial) report(w io.Writer) error {
	var b strings.Builder
	state, platform := map[string]int{}, map[string]int{}
	var find, embed []float64
	places := map[int]int{}
	for _, p := range t.places {
		places[p.Picture]++
	}
	var named, namedFound, none, noneFound, empty int
	for _, p := range t.pics {
		state[p.State]++
		if p.State != "done" {
			continue
		}
		platform[p.Job.Platform]++
		find = append(find, float64(p.FindMS)/1000)
		n := places[p.Number]
		if n > 0 {
			embed = append(embed, float64(p.EmbedMS)/1000/float64(n))
		} else {
			empty++
		}
		if r, ok := t.read[p.Number]; ok && r > 0 {
			named++
			namedFound += min(n, 1)
		} else if ok {
			none++
			noneFound += min(n, 1)
		}
	}
	fmt.Fprintf(&b, "Logo finder, test %q: %d pictures looked at", t.run, state["done"])
	for i, p := range slices.Sorted(maps.Keys(platform)) {
		fmt.Fprintf(&b, "%s%s %d", map[bool]string{true: " (", false: ", "}[i == 0], p, platform[p])
	}
	if len(platform) > 0 {
		b.WriteString(")")
	}
	fmt.Fprintf(&b, "; %d gone or unreadable, %d drawn but not needed, %d still waiting.\n", state["gone"], state["spare"], state["waiting"])
	if state["done"] == 0 {
		_, err := io.WriteString(w, b.String())
		return err
	}
	fmt.Fprintf(&b, "Time: finding the places %.1f s a picture (slowest %.1f), a fingerprint %.2f s.\n", mean(find), slices.Max(find), mean(embed))
	fmt.Fprintf(&b, "\nHow sure the finder is, and how many places that gives:\n  at least   places   a picture\n")
	for _, l := range logoLines {
		n := 0
		for _, p := range t.places {
			if p.Score >= l {
				n++
			}
		}
		fmt.Fprintf(&b, "  %8.2f %8d %11.1f\n", l, n, float64(n)/float64(state["done"]))
	}
	fmt.Fprintf(&b, "\nThe paid reading named a logo in %d of these pictures: the finder has a place in %d of them. It named none in %d: the finder has a place in %d.\n", named, namedFound, none, noneFound)
	inGroups := len(t.places) - t.alone
	fmt.Fprintf(&b, "\nGroups at likeness %.2f: %d over two or more pictures, with %d of %d places; %d places in none.\n", t.line, len(t.groups), inGroups, len(t.places), t.alone)
	source := map[int]string{}
	for _, p := range t.pics {
		source[p.Number] = p.Job.SourceID
	}
	several, sizes := 0, []string{}
	for i, g := range t.groups {
		pages := map[string]bool{}
		for _, x := range g {
			pages[source[t.places[x].Picture]] = true
		}
		if len(pages) > 1 {
			several++
		}
		if i < 10 {
			sizes = append(sizes, strconv.Itoa(t.over(g)))
		}
	}
	if len(t.groups) > 0 {
		fmt.Fprintf(&b, "%d of them are over more than one page. Pictures in the largest: %s.\n", several, strings.Join(sizes, ", "))
	}
	fmt.Fprintf(&b, "\nOn the page for a person: %d pictures and %d groups.\n", len(t.shown()), len(t.asked()))
	_, err := io.WriteString(w, b.String())
	return err
}

func mean(vs []float64) float64 {
	if len(vs) == 0 {
		return 0
	}
	var s float64
	for _, v := range vs {
		s += v
	}
	return s / float64(len(vs))
}

// code ties marks to a page: other pictures or other groups give another.
func (t *logoTrial) code() string {
	h := fnv.New32a()
	for _, p := range t.shown() {
		_, _ = fmt.Fprintf(h, "%d %s\n", p.Number, p.Job.MediaID)
	}
	for _, g := range t.asked() {
		_, _ = fmt.Fprintln(h, g)
	}
	return fmt.Sprintf("L%06X", h.Sum32()&0xFFFFFF)
}

//go:embed logos_sheet.html
var logosSheetHTML string

//go:embed logos_sheet.css
var logosSheetCSS string

//go:embed logos_sheet.js
var logosSheetJS string

var logosSheet = template.Must(template.New("logos").Parse(logosSheetHTML))

type logoBox struct {
	N                        int
	Left, Top, Width, Height template.CSS // percent of the picture
	Crop                     template.URL
}

func jpegURL(b []byte) template.URL {
	return template.URL("data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(b)) // #nosec G203 -- a JPEG of our own making
}

// page writes the page on which a person marks what the finder found: one
// file that needs nothing from the network.
func (t *logoTrial) page(w io.Writer) (pictures, groups int, err error) {
	type picture struct {
		N, Width, Height int
		Copy             template.URL
		Boxes            []logoBox
	}
	type group struct {
		N, Pictures int
		Crops       []template.URL
	}
	var ps []picture
	percent := func(v float32, of int) template.CSS {
		return template.CSS(strconv.FormatFloat(100*float64(v)/float64(of), 'f', 2, 64) + "%") // #nosec G203 -- a number
	}
	for i, p := range t.shown() {
		x := picture{N: i + 1, Width: p.Width, Height: p.Height, Copy: jpegURL(p.Copy)}
		for _, q := range t.of(p.Number) {
			x.Boxes = append(x.Boxes, logoBox{N: q.Nth, Crop: jpegURL(q.Crop),
				Left: percent(q.Box[0], p.Width), Top: percent(q.Box[1], p.Height), Width: percent(q.Box[2], p.Width), Height: percent(q.Box[3], p.Height)})
		}
		ps = append(ps, x)
	}
	if len(ps) == 0 {
		return 0, 0, errors.New("no picture looked at yet: no page made")
	}
	var gs []group
	for i, g := range t.asked() {
		x := group{N: i + 1, Pictures: t.over(g)}
		// A few of a large group, evenly.
		n := min(len(g), logoGroupCrops)
		for k := range n {
			x.Crops = append(x.Crops, jpegURL(t.places[g[k*len(g)/n]].Crop))
		}
		gs = append(gs, x)
	}
	return len(ps), len(gs), writePage(w, logosSheet, logosSheetCSS, logosSheetJS, map[string]any{"Pictures": ps, "Groups": gs, "Code": t.code()})
}

// logoMarks is what a person said.
type logoMarks struct {
	right   map[int][]int // by the picture's place on the page: the boxes that are logos
	missing map[int]int
	group   map[int]byte // s: one logo; m: several; n: no logo
}

func parseLogoMarks(s, code string) (logoMarks, error) {
	m := logoMarks{right: map[int][]int{}, missing: map[int]int{}, group: map[int]byte{}}
	words := strings.Fields(s)
	if len(words) < 2 {
		return m, errors.New("logos score: no marks given\n" + logosUsage)
	}
	if words[0] != code {
		return m, fmt.Errorf("logos score: these marks (%.10q) aren't of this test's page (%s)", words[0], code)
	}
	for _, x := range words[1:] {
		bad := fmt.Errorf("logos score: %.20q isn't a mark", x)
		if g, ok := strings.CutPrefix(x, "g"); ok {
			if len(g) < 2 || !strings.ContainsAny(g[len(g)-1:], "smn") {
				return m, bad
			}
			n, err := strconv.Atoi(g[:len(g)-1])
			if err != nil || n < 1 || m.group[n] != 0 {
				return m, bad
			}
			m.group[n] = g[len(g)-1]
			continue
		}
		boxes, missing, ok := strings.Cut(x, "+")
		k, err := strconv.Atoi(missing)
		if !ok || err != nil || k < 0 || k > 4 {
			return m, bad
		}
		var ns []int
		for _, f := range strings.Split(boxes, ".") {
			n, err := strconv.Atoi(f)
			if err != nil || n < 1 {
				return m, bad
			}
			ns = append(ns, n)
		}
		if _, twice := m.missing[ns[0]]; twice {
			return m, bad
		}
		m.right[ns[0]], m.missing[ns[0]] = ns[1:], k
	}
	return m, nil
}

// score prints how the finder did by a person's marks: counts only.
func (t *logoTrial) score(w io.Writer, line string) error {
	m, err := parseLogoMarks(line, t.code())
	if err != nil {
		return err
	}
	shown := t.shown()
	right, wrong := make([]int, len(logoLines)), make([]int, len(logoLines))
	all, missing, with, foundIn := 0, 0, 0, make([]int, len(logoLines))
	for n, k := range m.missing {
		if n > len(shown) {
			return fmt.Errorf("logos score: the page has no picture %d", n)
		}
		boxes := t.of(shown[n-1].Number)
		logo := map[int]bool{}
		for _, x := range m.right[n] {
			if x > len(boxes) || logo[x] {
				return fmt.Errorf("logos score: picture %d has no box %d, or it is given twice", n, x)
			}
			logo[x] = true
		}
		all += len(logo) + k
		missing += k
		if len(logo)+k > 0 {
			with++
		}
		for i, l := range logoLines {
			in := false
			for _, q := range boxes {
				switch {
				case q.Score < l:
				case logo[q.Nth]:
					right[i]++
					in = true
				default:
					wrong[i]++
				}
			}
			if in {
				foundIn[i]++
			}
		}
	}
	var b strings.Builder
	seen := len(m.missing)
	fmt.Fprintf(&b, "Logo finder, test %q, by a person's marks: %d of %d pictures, %d of them with a logo; %d logos in all, %d of them without a box.\n", t.run, seen, len(shown), with, all, missing)
	if all > 0 && seen > 0 {
		b.WriteString("\n  at least   logos found   pictures with a logo where one is found   wrong places a picture\n")
		for i, l := range logoLines {
			fmt.Fprintf(&b, "  %8.2f %8d (%3.0f %%) %27d (%3.0f %%) %24.1f\n", l, right[i], 100*float64(right[i])/float64(all), foundIn[i], 100*float64(foundIn[i])/float64(max(with, 1)), float64(wrong[i])/float64(seen))
		}
	}
	var one, several, none int
	for n, x := range m.group {
		if n > len(t.asked()) {
			return fmt.Errorf("logos score: the page has no group %d", n)
		}
		switch x {
		case 's':
			one++
		case 'm':
			several++
		default:
			none++
		}
	}
	fmt.Fprintf(&b, "\nGroups at likeness %.2f: %d of %d looked at: %d hold one logo, %d several, %d no logo.\n", t.line, len(m.group), len(t.asked()), one, several, none)
	_, err = io.WriteString(w, b.String())
	return err
}
