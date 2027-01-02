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
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/eval"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/openaicompat"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/writing"
)

const modelsUsage = `usage: sb-analysis models ask --run r --models "MODEL[@EFFORT][+single][+media][+WIDTH][:TEXTS],..." [--comments 600] [--posts 400 | --pictures 300 [--platforms instagram] [--writing URL]] [--max-usd 15]
       sb-analysis models ask --run r --models today+media --with-media [--comments 600] [--posts 300]
       sb-analysis models ask --run r --models today+media --with-speech 60 [--comments 400] [--posts 0]
       sb-analysis models ask --run r --models today+about,today+seen [--posts 200]
       sb-analysis models ask --run r --models today+see --pictures 300
       sb-analysis models report --run r | --run r,r2
       sb-analysis models sheet --run r[,r2] --models "MODEL,MODEL" [--texts 200] [--only little,speech] [--hide-shown] > models-sheet.html
       sb-analysis models score --run r[,r2] --models "MODEL,MODEL" [--texts 200] [--only little,speech] "CODE 1A 2= 3B 4x"
       sb-analysis models sheet --run r --pictures 50 [--models "MODEL,MODEL"] > writing.html
       sb-analysis models score --run r [--models "MODEL,MODEL"] "CODE 3ab 7c"
       sb-analysis models clear --run r`

// modelsCmd has other models read what today's model reads too, and
// shows how they did. ask makes paid calls, up to a limit of its own over
// all runs. Counts only, except sheet: it prints texts, or pictures with what
// was read in them, as the reader's page, and only on standard output.
func modelsCmd(args []string) error {
	if len(args) == 0 || !slices.Contains([]string{"ask", "report", "sheet", "score", "clear"}, args[0]) {
		return errors.New(modelsUsage)
	}
	fs := flag.NewFlagSet("models "+args[0], flag.ExitOnError)
	run := fs.String("run", "", "the trial's name: the same name goes on with the same texts, a new one draws new ones")
	needRun := func(several bool) error {
		if *run == "" {
			return errors.New("--run names the trial\n" + modelsUsage)
		}
		if !several && strings.Contains(*run, ",") {
			return errors.New("--run names one run here: several go with report, and with sheet and score of texts")
		}
		return nil
	}
	switch args[0] {
	case "ask":
		var c modelsAsk
		fs.StringVar(&c.models, "models", "", `the other models, comma-separated: MODEL[@EFFORT][+single][+media][+WIDTH][:TEXTS]; the effort goes along as reasoning_effort, "nothink" says it in the chat template; +single asks for each label on its own; +media tells it what the post's pictures and videos show, and today+media is today's model told so (+media2 to +media9: the same, asked anew in a run that has it from an older version); today+about asks about posts once more, with what they show, and only what each is about as a whole; today+seen asks the same along with the post's picture, in a run of its own that draws --posts posts whose one picture still waits; today+see (with --pictures) asks only what is in a picture, as with analysis.media.perceive_only; +640 (with --pictures) gives it the pictures with writing in them at most 640 pixels wide, and today+640 is today's model; TEXTS: only so many`)
		fs.StringVar(&c.provider, "provider", "deepinfra", "where the other models are (analysis.providers, an openai_compat one); on a server of our own (server: vllm) they cost nothing")
		fs.IntVar(&c.comments, "comments", 600, "comments a new run reads, the same number from each platform")
		fs.IntVar(&c.posts, "posts", 400, "posts a new run reads, the same number from each platform")
		fs.IntVar(&c.pictures, "pictures", 0, "pictures a new run reads instead of texts, the same number from each platform")
		fs.StringVar(&c.platforms, "platforms", "", "a new run's pictures come from these platforms only, comma-separated, such as instagram (empty: from all)")
		fs.BoolVar(&c.withMedia, "with-media", false, "a new run draws texts of posts whose picture or video was read, half of them of posts with little text of their own; --comments and --posts are then how many in all")
		fs.IntVar(&c.speech, "with-speech", 0, "a new run draws texts of posts with a video in which at least so many letters are said, such as 60, each platform in its own share, and none of a post that a run had before; --comments and --posts are then how many in all")
		writer := fs.String("writing", "", "our own reader of the writing in pictures (deploy/ocr/server.py), which reads the same pictures, for nothing")
		fs.IntVar(&c.perPost, "per-post", 20, "at most this many comments of one post")
		fs.IntVar(&c.days, "days", 3, "texts published, or pictures announced, in the last days")
		fs.Uint64Var(&c.seed, "seed", 1, "another seed draws other texts")
		fs.Float64Var(&c.maxUSD, "max-usd", 15, "what all runs together may cost")
		fs.Float64Var(&c.temperature, "temperature", 0.2, "the other models' temperature")
		return withApp("models", args[1:], fs, func(ctx context.Context, a *app.App) error {
			if err := needRun(false); err != nil {
				return err
			}
			c.run = *run
			if *writer != "" {
				if c.pictures == 0 {
					return errors.New("--writing goes with --pictures")
				}
				c.writing = &writing.Client{URL: *writer, HTTP: &http.Client{Timeout: 2 * time.Minute}}
				if err := c.writing.Wait(ctx, 3*time.Minute); err != nil {
					return err
				}
			}
			if err := a.RefreshTaxonomy(ctx); err != nil {
				return err
			}
			if err := a.RefreshEntities(ctx); err != nil {
				return err
			}
			var files media.Objects
			if c.pictures > 0 || strings.Contains(c.models, pipeline.TrialSeen) {
				var err error
				if files, err = openFiles(ctx, a); err != nil {
					return err
				}
			}
			return c.ask(ctx, a.Pipeline, files, os.Stdout)
		})
	case "report":
		open := openStore(fs, args[1:])
		if err := needRun(true); err != nil {
			return err
		}
		st, closeDB, err := open()
		if err != nil {
			return err
		}
		defer closeDB()
		if runs := strings.Split(*run, ","); len(runs) > 1 {
			return writeWhere(context.Background(), &ew{w: os.Stdout}, st, runs)
		}
		return writeModelReport(context.Background(), os.Stdout, st, *run)
	case "clear":
		open := openStore(fs, args[1:])
		if err := needRun(false); err != nil {
			return err
		}
		st, closeDB, err := open()
		if err != nil {
			return err
		}
		defer closeDB()
		n, err := st.ClearTrialCopies(context.Background(), *run)
		if err != nil {
			return err
		}
		fmt.Printf("%d copies of pictures deleted; what was read in them stays\n", n)
		return nil
	}
	names := fs.String("models", "", "the models beside today's, comma-separated, as the report names them")
	texts := fs.Int("texts", 200, "texts on the page")
	only := fs.String("only", "", "only texts of posts with one of these, comma-separated: little, some or much text of their own (under 60 letters, up to 200, more); speech (a video in which something is said), silent (a video without), picture, cover (only a video's cover was read)")
	pictures, hideShown := 0, false
	if args[0] == "sheet" {
		fs.BoolVar(&hideShown, "hide-shown", false, "leave out what a program found in the post's pictures and videos: who marks has to open the post, and can't take that for the truth")
		fs.IntVar(&pictures, "pictures", 0, "at most so many pictures on the page, with the writing that each model read in them, instead of texts; 30 minutes' worth")
	}
	open := openStore(fs, args[1:])
	line := strings.Join(fs.Args(), " ")
	ofPictures := pictures > 0 || args[0] == "score" && strings.HasPrefix(line, "W")
	if err := needRun(!ofPictures); err != nil {
		return err
	}
	tags, err := parseTags(*only)
	if err != nil {
		return err
	}
	if ofPictures {
		st, closeDB, err := open()
		if err != nil {
			return err
		}
		defer closeDB()
		ctx := context.Background()
		t, err := writingsOf(ctx, st, *run, *names)
		if err != nil {
			return err
		}
		if args[0] == "score" {
			if err := t.score(os.Stdout, line); err != nil {
				return err
			}
			// Nobody needs them any more: the page holds its own.
			n, err := st.ClearTrialCopies(ctx, *run)
			if err != nil {
				return err
			}
			fmt.Printf("\n%d copies of pictures deleted from the database\n", n)
			return nil
		}
		n, err := t.page(ctx, os.Stdout, st, *run, pictures)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "%d pictures on the page. It shows people: keep it on this computer, out of chats and git, and delete it once the marks are sent.\n", n)
		return nil
	}
	if *names == "" || *texts < 1 {
		return errors.New("--models names the models beside today's, and --texts is above 0\n" + modelsUsage)
	}
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	ctx := context.Background()
	p, err := modelPairsOf(ctx, st, *run, strings.Split(*names, ","), *texts, tags...)
	if err != nil {
		return err
	}
	if args[0] == "score" {
		return p.score(ctx, os.Stdout, st, line)
	}
	tax, err := st.LoadTaxonomy(ctx)
	if err != nil {
		return err
	}
	p.hideShown = hideShown
	n, err := p.sheet(ctx, os.Stdout, st, tax)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "%d texts on the page. It holds what people wrote: keep it on this computer, out of chats and git, and delete it once the marks are sent.\n", n)
	return nil
}

type modelsAsk struct {
	run, models, provider string
	comments, posts       int
	pictures              int
	platforms             string
	withMedia             bool
	speech                int
	perPost, days         int
	seed                  uint64
	maxUSD, temperature   float64
	writing               *writing.Client // nil: no reader of our own
}

func (c modelsAsk) ask(ctx context.Context, p *pipeline.Pipeline, files media.Objects, w io.Writer) error {
	if c.perPost < 1 || c.days < 1 || c.maxUSD <= 0 || c.comments < 0 || c.posts < 0 || c.pictures < 0 {
		return errors.New("--per-post, --days and --max-usd must be above 0")
	}
	pc, ok := p.Cfg.Providers[c.provider]
	if !ok || pc.Kind != "openai_compat" || pc.BaseURL == "" {
		return fmt.Errorf("provider %q isn't set up, or isn't an openai_compat one", c.provider)
	}
	ways := []pipeline.ModelWay{{Model: pipeline.TrialToday}}
	for _, s := range strings.Split(c.models, ",") {
		way, err := pipeline.ParseModelWay(s)
		if err != nil {
			return err
		}
		if (way.Single || way.Media || way.About || way.Seen) && c.pictures > 0 {
			return fmt.Errorf("%s: +single, +media, +about and +seen are for texts", way.Name())
		}
		if way.Width > 0 && c.pictures == 0 {
			return fmt.Errorf("%s: a width is for --pictures", way.Name())
		}
		if way.See && c.pictures == 0 {
			return fmt.Errorf("%s is for --pictures", way.Name())
		}
		if way.Model != pipeline.TrialToday && !pc.Own() && !p.Pricing.Known(way.Model) {
			return fmt.Errorf("no price for %q in analysis.pricing", way.Model)
		}
		if slices.ContainsFunc(ways, func(o pipeline.ModelWay) bool { return o.Name() == way.Name() }) {
			return fmt.Errorf("%s is there twice", way.Name())
		}
		ways = append(ways, way)
	}
	var platforms []string
	for s := range strings.SplitSeq(c.platforms, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		if c.pictures == 0 {
			return errors.New("--platforms goes with --pictures")
		}
		if !slices.ContainsFunc(trialPlatforms, func(p trialPlatform) bool { return p.name == s }) {
			return fmt.Errorf("--platforms: there is no %q", s)
		}
		platforms = append(platforms, s)
	}
	timeout := 5 * time.Minute
	if pc.Own() && pc.Timeout > 0 {
		timeout = pc.Timeout
	}
	t := &pipeline.ModelTrial{P: p, Run: c.run, MaxUSD: c.maxUSD, Temperature: c.temperature, Pictures: c.pictures > 0, Own: pc.Own(),
		// Its own connection: a model that fails here must not close the way
		// for what production asks the same provider.
		Others: openaicompat.New(openaicompat.Config{BaseURL: pc.BaseURL, APIKey: pc.APIKey, Timeout: timeout, MaxRetries: 2, OldMaxTokens: !pc.Own(), VLLM: pc.Own()})}
	since := time.Now().AddDate(0, 0, -c.days)
	texts, err := p.Store.TrialTexts(ctx, c.run)
	if err != nil {
		return err
	}
	pictures, err := p.Store.TrialPictures(ctx, c.run)
	if err != nil {
		return err
	}
	if (c.withMedia || c.speech > 0) && t.Pictures {
		return errors.New("--with-media and --with-speech are for texts, not for --pictures")
	}
	if c.withMedia && c.speech > 0 || c.speech < 0 {
		return errors.New("--with-speech is above 0 and goes without --with-media: a video with speech was read")
	}
	if t.Pictures && len(texts) > 0 || !t.Pictures && len(pictures) > 0 {
		return fmt.Errorf("run %q is one of the other kind: texts and pictures each need a --run of their own", c.run)
	}
	var plan []pipeline.TrialQuestion
	gone := 0
	seen := slices.ContainsFunc(ways, func(w pipeline.ModelWay) bool { return w.Seen })
	if seen {
		if c.withMedia || c.speech > 0 {
			return errors.New("--with-media and --with-speech draw posts whose files were read, and are deleted: today+seen needs a --run of its own without them")
		}
		if gone, err = (&media.Worker{P: p, Objects: files, Cfg: p.Cfg.Media}).TrialSeen(ctx, t, media.TrialSample{All: c.posts, Since: since, Seed: c.seed}); err != nil {
			return err
		}
		ways = append(ways, pipeline.ModelWay{Model: pipeline.TrialToday, Picture: true})
	}
	if t.Pictures {
		sample := media.TrialSample{Each: trialEach(c.pictures), Platforms: platforms, Since: since, Seed: c.seed}
		if n := len(platforms); n > 0 {
			sample.Each = (c.pictures + n - 1) / n
		}
		for _, way := range ways {
			if way.Width > 0 && !slices.Contains(sample.Widths, way.Width) {
				sample.Widths = append(sample.Widths, way.Width)
			}
		}
		if c.writing != nil {
			sample.Side = writingSide
		}
		plan, gone, err = (&media.Worker{P: p, Objects: files, Cfg: p.Cfg.Media}).TrialPictures(ctx, c.run, sample)
	} else {
		sample := pipeline.TrialSample{Comments: trialEach(c.comments), Posts: trialEach(c.posts), PerPost: c.perPost, Since: since, Seed: c.seed}
		if c.withMedia {
			sample.Comments, sample.Posts, sample.WithMedia = c.comments, c.posts, true
		}
		if c.speech > 0 {
			sample.Comments, sample.Posts, sample.Speech = c.comments, c.posts, c.speech
		}
		plan, err = t.Plan(ctx, sample)
	}
	if err != nil {
		return err
	}
	usd, spent, err := t.Expected(ctx, ways, plan)
	if err != nil {
		return err
	}
	if spent+usd > c.maxUSD {
		return fmt.Errorf("about $%.2f, and all runs so far cost $%.2f: above --max-usd %.2f. Fewer models, a higher limit, or fewer texts under a new --run", usd, spent, c.maxUSD)
	}
	o := &ew{w: w}
	o.printf("expected cost: at most about $%.2f; all runs so far: $%.2f of $%.2f\n", usd, spent, c.maxUSD)
	if t.Pictures {
		o.printf("%d pictures to ask about; %d others passed over, their files gone or unreadable\n", len(plan), gone)
	}
	if seen {
		o.printf("%d posts with one picture to ask about; %d others passed over, their files gone or unreadable\n", len(t.Seen), gone)
	}
	if o.err != nil {
		return o.err
	}
	// Our own reader beside them: the files are in memory.
	var own strings.Builder
	read := make(chan error, 1)
	go func() {
		if c.writing == nil {
			read <- nil
			return
		}
		read <- readWriting(ctx, p.Store, c.run, c.writing, plan, &own)
	}()
	// What was answered is shown, however it ended.
	asked := errors.Join(t.Ask(ctx, ways, plan), <-read)
	o.printf("%s", own.String())
	for _, way := range ways {
		r, err := t.Reads(ctx, way, plan)
		if err != nil {
			return errors.Join(asked, err)
		}
		if way.Width > 0 {
			o.printf("%s: %d of the %d pictures are wider otherwise, and in %d of these today's model found writing the first time; it was asked about %d\n", way.Name(), r.Wider, len(plan), r.Written, r.Asked)
		}
		if r.Asked == 0 {
			o.printf("%s was asked for and had nothing to read\n", way.Name())
		}
	}
	if o.err != nil {
		return o.err
	}
	return errors.Join(asked, writeModelReport(ctx, w, p.Store, c.run))
}

// trialEach is how many of each platform make n in all, or a few more.
func trialEach(n int) int { return (n + len(trialPlatforms) - 1) / len(trialPlatforms) }

type trialPlatform struct{ code, name, ar, site string }

// trialPlatforms are the platforms by the code that begins a content ID.
var trialPlatforms = []trialPlatform{
	{"fb", "facebook", "فيسبوك", "Facebook"}, {"ig", "instagram", "إنستغرام", "Instagram"}, {"tt", "tiktok", "تيك توك", "TikTok"}, {"yt", "youtube", "يوتيوب", "YouTube"},
}

//go:embed models_sheet.html
var modelsSheetHTML string

var modelsSheet = template.Must(template.New("sheet").Parse(modelsSheetHTML))

// modelPair is one text that today's model and another one read differently.
type modelPair struct {
	text         store.TrialText
	model        int // which of the names
	otherFirst   bool
	today, other core.Result
}

// modelPairs are the texts of a reader's page.
type modelPairs struct {
	names []string
	code  string // tells the page's line from another page's
	last  int    // the last number given in the run
	pairs []modelPair
	// seen is what the run itself read in its posts' pictures.
	seen map[string]store.SeenPicture
	// hideShown leaves what the posts show off the page.
	hideShown bool
}

// modelPairsOf picks the page's texts: the first ones, in the order of their
// numbers (drawn at random), that one of the models read differently, and
// that model. Of several runs, comma-separated, each gives one in turn. only:
// those of posts with one of these tags (postTags). The same call picks the same
// ones again; an erased text only makes room for one more at the end.
func modelPairsOf(ctx context.Context, st *store.Store, run string, names []string, n int, only ...string) (*modelPairs, error) {
	p := &modelPairs{}
	for _, name := range names {
		p.names = append(p.names, strings.TrimSpace(name))
	}
	runs, err := loadRuns(ctx, st, strings.Split(run, ","))
	if err != nil {
		return nil, err
	}
	p.seen, p.last = runs.seen, runs.last
	for _, name := range p.names {
		if !slices.ContainsFunc(runs.by, func(by map[trialPass]map[string]core.Result) bool { return len(by[trialPass{name, 1}]) > 0 }) {
			return nil, fmt.Errorf("%q read nothing in run %q: the names are the report's", name, run)
		}
	}
	key := []string{run, strings.Join(p.names, ","), fmt.Sprint(n)}
	if len(only) > 0 {
		key = append(key, strings.Join(only, ","))
		if err := runs.tag(ctx, st); err != nil {
			return nil, err
		}
	}
	p.code = fmt.Sprintf("m%06x", hashOf(key...)&0xffffff)
	found := make([][]modelPair, len(runs.texts))
	for i, texts := range runs.texts {
		for _, x := range texts {
			if len(found[i]) == n {
				break
			}
			if len(only) > 0 && !runs.has(x.ContentID, only...) {
				continue
			}
			if pair, ok := p.pair(x, runs.by[i]); ok {
				found[i] = append(found[i], pair)
			}
		}
	}
	for k := 0; k < n && len(p.pairs) < n; k++ {
		for _, pairs := range found {
			if k < len(pairs) && len(p.pairs) < n {
				p.pairs = append(p.pairs, pairs[k])
			}
		}
	}
	return p, nil
}

// pair is a text with today's reading and one of the models' that differs from
// it, if one does. by is what its run read.
func (p *modelPairs) pair(x runText, by map[trialPass]map[string]core.Result) (modelPair, bool) {
	today, ok := by[trialPass{pipeline.TrialToday, 1}][x.ContentID]
	if !ok {
		return modelPair{}, false
	}
	h := hashOf(x.run, fmt.Sprint(x.place))
	for i := range p.names {
		m := (int(h%1024) + i) % len(p.names)
		other, ok := by[trialPass{p.names[m], 1}][x.ContentID]
		if _, media := pipeline.MediaWay(p.names[m]); media {
			// Only where the model says the same twice without the
			// picture: what differs then comes from the picture.
			again, twice := by[trialPass{pipeline.TrialToday, 2}][x.ContentID]
			if pipeline.WholeWay(p.names[m]) { // the names are the first's in both
				again = pipeline.WholePost(today, again)
			}
			ok = ok && (!twice || !pipeline.WorthReading(&today, &again))
		}
		if ok && pipeline.WorthReading(&today, &other) {
			return modelPair{text: x.TrialText, model: m, otherFirst: h>>20&1 == 1, today: today, other: other}, true
		}
	}
	return modelPair{}, false
}

func hashOf(parts ...string) uint64 {
	h := fnv.New64a()
	for _, s := range parts {
		_, _ = h.Write([]byte(s + "\x00"))
	}
	// FNV's low bits of short texts are alike: mix them once more.
	x := h.Sum64()
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	return x ^ x>>33
}

// groups say by what the marks are counted besides all, for each text: whether
// it is a post or a comment, and, for a model that was told what the post's
// pictures and videos show, how much text the post has of its own.
func (p *modelPairs) groups(ctx context.Context, st *store.Store) (map[string][]string, error) {
	out := map[string][]string{}
	var media []store.TrialText
	for _, x := range p.pairs {
		out[x.text.ContentID] = []string{routeName(x.text.Route)}
		if _, ok := pipeline.MediaWay(p.names[x.model]); ok {
			media = append(media, x.text)
		}
	}
	if len(media) == 0 {
		return out, nil
	}
	items, err := st.TrialItems(ctx, media)
	if err != nil {
		return nil, err
	}
	var need []string
	for _, it := range items {
		need = append(need, postOf(it))
	}
	posts, err := st.ItemsByID(ctx, need)
	if err != nil {
		return nil, err
	}
	shows, err := postsShow(ctx, st, posts, p.seen, shownLetters)
	if err != nil {
		return nil, err
	}
	for id, it := range items {
		text := pipeline.PostTextOf(it, posts)
		of := ", more text"
		if textnorm.OwnLetters(text) < pipeline.LittleText {
			of = ", little text"
		}
		kind := out[id][0]
		out[id] = append(out[id], kind+of)
		for _, t := range postTags[1] {
			if t.tag == tagsOf(text, shows[postOf(it)])[1] {
				out[id] = append(out[id], kind+", "+t.name)
			}
		}
	}
	return out, nil
}

// score reads the page's line and says which model read better.
func (p *modelPairs) score(ctx context.Context, w io.Writer, st *store.Store, line string) error {
	code, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
	if code != p.code {
		return fmt.Errorf("the line begins with %q, but this page's with %s: the runs, the models (in the same order), --texts and --only are those the page was made with", code, p.code)
	}
	marks, err := eval.ParseMarks(rest)
	if err != nil {
		return err
	}
	groups, err := p.groups(ctx, st)
	if err != nil {
		return err
	}
	by := make([][]eval.TextPair, len(p.names))
	for _, x := range p.pairs {
		by[x.model] = append(by[x.model], eval.TextPair{Place: x.text.Place, SecondFirst: x.otherFirst, Groups: groups[x.text.ContentID]})
	}
	for i, name := range p.names {
		if err := eval.WriteReadingMarks(w, name, by[i], p.last, marks); err != nil {
			return err
		}
	}
	return nil
}

type modelsSheetText struct {
	Place            int
	Kind, Link, Site string
	Page, Post, Text string
	Shows            []prompt.Shown // what the post's pictures and videos show
	A, B             modelsSheetReading
}

type modelsSheetReading struct {
	Mood, Intent string
	Topics       []string
	Names        []modelsSheetName
	Flags        []string
}

type modelsSheetName struct{ Name, Mood string }

// sheet writes the page on which a person marks the better reading of each
// text: one file that needs nothing from the network. It doesn't say which
// model read what, nowhere in its source either.
func (p *modelPairs) sheet(ctx context.Context, w io.Writer, st *store.Store, tax *taxonomy.Taxonomy) (int, error) {
	texts := make([]store.TrialText, len(p.pairs))
	for i, x := range p.pairs {
		texts[i] = x.text
	}
	items, err := st.TrialItems(ctx, texts)
	if err != nil {
		return 0, err
	}
	var need []string
	for _, it := range items {
		if it.Kind != core.KindPost {
			need = append(need, it.ThreadID)
			if it.ParentID != it.ThreadID {
				need = append(need, it.ParentID)
			}
		}
	}
	around, err := st.ItemsByID(ctx, need)
	if err != nil {
		return 0, err
	}
	posts := maps.Clone(around)
	maps.Copy(posts, items)
	shows, err := postsShow(ctx, st, posts, p.seen, pageShown)
	if err != nil {
		return 0, err
	}
	var out []modelsSheetText
	for _, x := range p.pairs {
		it, ok := items[x.text.ContentID]
		if !ok {
			continue
		}
		s := modelsSheetText{Place: x.text.Place, Kind: "منشور", Text: it.Text, Page: it.SourceName, Link: core.PostLink(it.ContentID),
			Shows: shows[postOf(it)], A: readingOf(&x.today, tax), B: readingOf(&x.other, tax)}
		if p.hideShown {
			s.Shows = nil
		}
		if it.Kind != core.KindPost {
			s.Kind = "تعليق"
			post := around[it.ThreadID]
			s.Link, s.Page, s.Post = core.PostLink(it.ThreadID), post.SourceName, firstOf(post.Text, 600)
			if up, ok := around[it.ParentID]; ok && it.ParentID != it.ThreadID {
				s.Kind = "ردّ على تعليق"
				s.Post += "\n\n↩ " + firstOf(up.Text, 300)
			}
		}
		for _, pl := range trialPlatforms {
			if pl.code == core.PlatformCode(it.ContentID) {
				s.Site = pl.ar
			}
		}
		if x.otherFirst {
			s.A, s.B = s.B, s.A
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return 0, errors.New("the models read no text differently: no page made")
	}
	return len(out), writeSheet(w, modelsSheet, map[string]any{"Texts": out, "Key": p.code, "Hidden": p.hideShown})
}

func firstOf(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// The page's words for a reading.
var (
	moodsAR = map[string]string{"positive": "إيجابي", "negative": "سلبي", "neutral": "محايد", "mixed": "مختلط"}
	// intentsAR has every value of prompt.Intents.
	intentsAR = map[string]string{"complaint": "شكوى", "praise": "مدح", "question": "سؤال", "request": "طلب", "suggestion": "اقتراح",
		"purchase_intent": "رغبة في الشراء", "churn_threat": "تهديد بترك الشركة", "recommendation": "توصية", "information": "معلومة أو خبر",
		"giveaway_entry": "مشاركة في مسابقة", "greeting_religious": "تحية أو دعاء", "tagging": "إشارة إلى شخص", "spam_ad": "إعلان مزعج", "other": "غير ذلك"}
)

func readingOf(r *core.Result, tax *taxonomy.Taxonomy) modelsSheetReading {
	out := modelsSheetReading{Mood: moodsAR[r.Sentiment], Intent: intentsAR[r.Intent]}
	for _, id := range r.Topics {
		name := id
		if x, ok := tax.Get(id); ok {
			if name = x.AR; name == "" {
				name = x.EN
			}
		}
		out.Topics = append(out.Topics, name)
	}
	for _, e := range r.Entities {
		out.Names = append(out.Names, modelsSheetName{e.Name, moodsAR[e.Sentiment]})
	}
	for _, f := range []struct {
		on bool
		ar string
	}{{r.Sarcasm, "سخرية"}, {r.Spam, "إعلان مزعج"}, {r.AdType != "", "ترويج"}, {r.Toxicity == "mild" || r.Toxicity == "severe", "إساءة"},
		{r.Hate, "خطاب كراهية"}, {r.Harassment, "مضايقة"}, {r.Threat, "تهديد"}, {r.Urgent, "أمر عاجل"}} {
		if f.on {
			out.Flags = append(out.Flags, f.ar)
		}
	}
	return out
}
