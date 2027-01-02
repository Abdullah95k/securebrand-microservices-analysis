package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/marks"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const marksUsage = `usage: sb-analysis marks sheet [--run measure-1] [--texts 500] [--twice 50] [--days 3] > marks.html
       sb-analysis marks save "measure-1:500+50 1p 2nai 3ohk 4um"
       sb-analysis marks classify [--run measure-1] [--url http://127.0.0.1:8080] [--name small-model] [--posts]
       sb-analysis marks vectors [--run measure-1] [--url http://127.0.0.1:8080] [--name vectors] [--max-usd 0.10]
       sb-analysis marks report [--run measure-1]`

// marksPart is how many cards of the page go into one line to send.
const marksPart = 100

// marksCmd is a person's reading of our comments, which every model is
// measured against (owner D-172; docs/runbooks/analysis.md "A person's marks").
// sheet prints comments: only on standard output, never in a Job. The others
// print counts. classify has our own small model read the same comments
// (marks_classify.go), vectors a plain classifier on their vectors
// (marks_vectors.go); other models read them with "sb-analysis models ask
// --run", under the same name.
func marksCmd(args []string) error {
	if len(args) > 0 && args[0] == "vectors" {
		return marksVectorsCmd(args[1:])
	}
	if len(args) == 0 || !slices.Contains([]string{"sheet", "save", "classify", "report"}, args[0]) {
		return errors.New(marksUsage)
	}
	fs := flag.NewFlagSet("marks "+args[0], flag.ExitOnError)
	c, own := marksSheet{}, marksClassify{}
	if args[0] != "save" {
		fs.StringVar(&c.run, "run", "measure-1", "the set's name: the same name shows the same comments again, a new one draws new ones")
	}
	if args[0] == "sheet" {
		fs.IntVar(&c.texts, "texts", 500, "comments on the page, the same number from each platform")
		fs.IntVar(&c.twice, "twice", 50, "comments of the first half that come again")
		fs.IntVar(&c.days, "days", 3, "comments published in the last days")
		fs.IntVar(&c.perPost, "per-post", 3, "at most this many comments of one post")
		fs.IntVar(&c.perRequest, "per-request", 5, "how many comments each model gets at once, all of one platform")
		fs.Uint64Var(&c.seed, "seed", 1, "another seed draws other comments")
	}
	if args[0] == "classify" {
		fs.StringVar(&own.url, "url", "http://127.0.0.1:8080", "the server of our own model (deploy/classify)")
		fs.StringVar(&own.name, "name", "small-model", "what the report calls it")
		fs.BoolVar(&own.posts, "posts", false, "read each comment a second time with its post, as NAME-post in the report")
		fs.DurationVar(&own.wait, "wait", 0, "wait so long for the server: it learns first")
	}
	open := openStore(fs, args[1:])
	if args[0] == "sheet" && (!marksRun.MatchString(c.run) || c.texts < len(trialPlatforms) || c.texts > 2000 || c.twice < 0 || c.twice > c.texts/2 ||
		c.days < 1 || c.perPost < 1 || c.perRequest < 1) {
		return errors.New("marks sheet: --run is letters, digits and -, --texts 4 to 2000, --twice at most half of them, the others at least 1\n" + marksUsage)
	}
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	ctx := context.Background()
	switch args[0] {
	case "save":
		return marksSave(ctx, os.Stdout, st, strings.Join(fs.Args(), " "))
	case "classify":
		own.run = c.run
		return own.ask(ctx, st, os.Stdout)
	case "report":
		return marksReport(ctx, os.Stdout, st, c.run)
	}
	return c.sheet(ctx, st, os.Stdout, os.Stderr)
}

var marksRun = regexp.MustCompile(`^[A-Za-z0-9-]{1,40}$`)

type marksSheet struct {
	run                                     string
	texts, twice, days, perPost, perRequest int
	seed                                    uint64
}

// draw picks the comments of a new run among those the service has read:
// where it reads 1 in so many, only among these, so the plain ones stand for
// all comments and not for the loud ones.
func (c marksSheet) draw(ctx context.Context, st *store.Store) ([]store.TrialText, error) {
	each := (c.texts + len(trialPlatforms) - 1) / len(trialPlatforms)
	pool, err := st.SampleTextsEvenly(ctx, core.RouteComment, time.Now().AddDate(0, 0, -c.days), 16*each, c.perPost, c.seed)
	if err != nil {
		return nil, err
	}
	if share := st.CommentShare; share > 0 {
		pool = slices.DeleteFunc(pool, func(it core.Item) bool { return !core.InSample(it.ContentID, share) })
	}
	drawn := marks.Draw(pool, each)
	// A model gets several comments at once, each under its post, as the
	// batches do with analysis.grouping.pack_items.
	rnd := rand.New(rand.NewPCG(c.seed, 2)) // #nosec G404 -- an order
	places := rnd.Perm(len(drawn))
	out := make([]store.TrialText, len(drawn))
	request, in, platform := 0, 0, ""
	for i, d := range drawn {
		if d.Item.Platform != platform || in == c.perRequest {
			request, in, platform = request+1, 0, d.Item.Platform
		}
		in++
		out[i] = store.TrialText{ContentID: d.Item.ContentID, CreatedAt: d.Item.CreatedAt, Place: places[i] + 1, Route: core.RouteComment, Request: request, Why: d.Why}
	}
	return out, nil
}

//go:embed marks_sheet.html
var marksSheetHTML string

//go:embed marks_sheet.css
var marksSheetCSS string

//go:embed marks_sheet.js
var marksSheetJS string

var marksTemplate = template.Must(template.New("marks").Parse(marksSheetHTML))

type marksCard struct {
	N, Part                          int
	Site, Page, Post, Up, Text, Link string
	Shows                            []prompt.Shown // what the post's pictures and videos show
}

// sheet writes the page to w, and counts to log.
func (c marksSheet) sheet(ctx context.Context, st *store.Store, w, log io.Writer) error {
	texts, err := st.TrialTexts(ctx, c.run)
	if err != nil {
		return err
	}
	if len(texts) == 0 {
		if texts, err = c.draw(ctx, st); err != nil {
			return err
		}
		if len(texts) == 0 {
			return errors.New("marks sheet: the AI read no comment published since then: no page made")
		}
		if err := st.SaveMarkTexts(ctx, c.run, texts); err != nil {
			return err
		}
	}
	n, why, of := 0, map[string]int{}, map[int]store.TrialText{}
	for _, x := range texts {
		if x.Why == "" {
			return fmt.Errorf("run %q is another trial's: --run needs a name of its own", c.run)
		}
		n = max(n, x.Place)
		why[x.Why]++
		of[x.Place] = x
	}
	items, err := st.TrialItems(ctx, texts)
	if err != nil {
		return err
	}
	var need []string
	for _, it := range items {
		need = append(need, it.ThreadID)
		if it.ParentID != it.ThreadID {
			need = append(need, it.ParentID)
		}
	}
	around, err := st.ItemsByID(ctx, need)
	if err != nil {
		return err
	}
	shows, err := postsShow(ctx, st, around, nil, pageShown)
	if err != nil {
		return err
	}
	var cards []marksCard
	for i, k := range marks.Cards(n, c.twice) {
		it, ok := items[of[k.Place].ContentID]
		if !ok {
			continue // erased or hidden meanwhile: the other cards keep their numbers
		}
		post := around[it.ThreadID]
		// As much of the post as a model is told.
		x := marksCard{N: i + 1, Part: i/marksPart + 1, Page: post.SourceName, Post: firstOf(post.Text, 1500), Text: it.Text, Link: core.PostLink(it.ThreadID), Shows: shows[it.ThreadID]}
		if up, ok := around[it.ParentID]; ok && it.ParentID != it.ThreadID {
			x.Up = firstOf(up.Text, 300)
		}
		for _, p := range trialPlatforms {
			if p.code == core.PlatformCode(it.ContentID) {
				x.Site = p.site
			}
		}
		cards = append(cards, x)
	}
	if len(cards) == 0 {
		return errors.New("marks sheet: none of the run's comments is there any more")
	}
	type part struct {
		N, First, Last int
		Cards          []marksCard
	}
	var parts []part
	for _, x := range cards {
		if len(parts) == 0 || parts[len(parts)-1].N != x.Part {
			parts = append(parts, part{N: x.Part, First: x.N})
		}
		p := &parts[len(parts)-1]
		p.Last, p.Cards = x.N, append(p.Cards, x)
	}
	key := fmt.Sprintf("%s:%d+%d", c.run, n, c.twice)
	if err := writePage(w, marksTemplate, logosSheetCSS+marksSheetCSS, marksSheetJS,
		map[string]any{"Parts": parts, "Cards": len(cards), "Key": key, "Minutes": (len(cards) + 4) / 5}); err != nil {
		return err
	}
	_, err = fmt.Fprintf(log, "%d cards in %d parts: %d comments (%s), %d of them twice.\n"+
		"The page holds what people wrote: keep it on this computer, out of chats and git, and delete it once every line is sent.\n",
		len(cards), len(parts), len(items), counted(why), len(cards)-len(items))
	return err
}

// marksSave keeps the marks of one line of the page, or of several.
func marksSave(ctx context.Context, w io.Writer, st *store.Store, line string) error {
	words := strings.Fields(line)
	if len(words) < 2 {
		return errors.New("marks save: no marks given\n" + marksUsage)
	}
	run, size, ok1 := strings.Cut(words[0], ":")
	a, b, ok2 := strings.Cut(size, "+")
	n, err1 := strconv.Atoi(a)
	twice, err2 := strconv.Atoi(b)
	if !ok1 || !ok2 || err1 != nil || err2 != nil || n < 1 || twice < 0 {
		return fmt.Errorf("marks save: %.40q isn't the beginning of a page's line, such as measure-1:500+50", words[0])
	}
	// Lines sent together each begin with the page's key.
	given, err := marks.Parse(slices.DeleteFunc(words[1:], func(x string) bool { return x == words[0] }))
	if err != nil {
		return fmt.Errorf("marks save: %w", err)
	}
	texts, err := st.TrialTexts(ctx, run)
	if err != nil {
		return err
	}
	of := map[int]string{}
	for _, x := range texts {
		if x.Why != "" && x.Place <= n {
			of[x.Place] = x.ContentID
		}
	}
	if len(of) == 0 {
		return fmt.Errorf("marks save: there is no set %q", run)
	}
	cards := marks.Cards(n, twice)
	var out []store.PersonMark
	gone := 0
	for i, m := range given {
		if i > len(cards) {
			return fmt.Errorf("marks save: there is no card %d on this page", i)
		}
		if id := of[cards[i-1].Place]; id != "" {
			out = append(out, store.PersonMark{ContentID: id, Again: cards[i-1].Again, Mark: m})
		} else {
			gone++
		}
	}
	kept, err := st.SavePersonMarks(ctx, run, out)
	if err != nil {
		return err
	}
	all, err := st.PersonMarks(ctx, run)
	if err != nil {
		return err
	}
	o := &ew{w: w}
	o.printf("%d marks kept; %d of %d in all\n", kept, len(all), len(cards))
	if gone += len(out) - kept; gone > 0 {
		o.printf("%d left out: their comments are erased\n", gone)
	}
	return o.err
}
