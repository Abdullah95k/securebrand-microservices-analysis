package main

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

//go:embed writing_sheet.html
var writingSheetHTML string

//go:embed writing_sheet.css
var writingSheetCSS string

//go:embed writing_sheet.js
var writingSheetJS string

var writingSheet = template.Must(template.New("writing").Parse(writingSheetHTML))

// writingGrades are what a person says of a text, the best first.
var writingGrades = []struct {
	letter byte
	name   string
}{{'a', "all right"}, {'b', "small mistakes"}, {'c', "important mistakes"}, {'d', "useless"}}

// writingRead is one picture of a run and what each reader read in it. Texts
// that are the same but for spelling a search doesn't tell apart are one.
type writingRead struct {
	number  int
	mediaID string
	texts   []string       // as the page shows them
	by      map[string]int // a reader: which of the texts is its
}

// writings are a run's pictures in the order of their numbers, which were
// drawn at random.
type writings struct {
	ways     []string
	code     string // tells the page's line from another run's
	pictures []writingRead
}

// writingsOf reads what each reader read, each once: today's model and the
// named ones, or every one of the run without names. The order of a picture's
// texts says nothing about whose they are, and is the same at every call.
func writingsOf(ctx context.Context, st *store.Store, run, names string) (*writings, error) {
	pictures, err := st.TrialPictures(ctx, run)
	if err != nil {
		return nil, err
	}
	readings, err := st.TrialPictureReadings(ctx, run)
	if err != nil {
		return nil, err
	}
	by := map[string]map[string]string{} // picture, reader: the text
	t := &writings{}
	var only []string
	for s := range strings.SplitSeq(names, ",") {
		if s = strings.TrimSpace(s); s != "" {
			only = append(only, s)
		}
	}
	for _, r := range readings {
		if r.Pass != 1 || len(only) > 0 && r.Way != pipeline.TrialToday && !slices.Contains(only, r.Way) {
			continue // today's model asked again, or a reader not wanted
		}
		if by[r.MediaID] == nil {
			by[r.MediaID] = map[string]string{}
		}
		by[r.MediaID][r.Way] = r.Result.TextInImage
		if !slices.Contains(t.ways, r.Way) {
			t.ways = append(t.ways, r.Way)
		}
	}
	slices.SortFunc(t.ways, func(a, b string) int {
		return cmp.Or(-cmp.Compare(btoi(a == pipeline.TrialToday), btoi(b == pipeline.TrialToday)), cmp.Compare(a, b))
	})
	for _, s := range only {
		if !slices.Contains(t.ways, s) {
			return nil, fmt.Errorf("run %q has no reader %q: models report names them", run, s)
		}
	}
	if len(t.ways) < 2 {
		return nil, fmt.Errorf("run %q has no pictures that two readers read", run)
	}
	t.code = fmt.Sprintf("W%06X", hashOf(run, strings.Join(t.ways, ","))&0xFFFFFF)
	for _, p := range pictures {
		x := writingRead{number: p.Request, mediaID: p.Job.MediaID, by: map[string]int{}}
		same := map[string][]string{} // a text, folded: its readers
		first := map[string]string{}
		for _, way := range t.ways {
			text, ok := by[x.mediaID][way]
			if !ok {
				continue
			}
			k := strings.Join(strings.Fields(textnorm.Normalize(text)), " ")
			if len(same[k]) == 0 {
				first[k] = text
			}
			same[k] = append(same[k], way)
		}
		ks := make([]string, 0, len(same))
		for k := range same {
			ks = append(ks, k)
		}
		if len(ks) == 0 || len(ks) == 1 && ks[0] == "" {
			continue // nobody saw any writing
		}
		slices.SortFunc(ks, func(a, b string) int {
			return cmp.Or(cmp.Compare(hashOf(t.code, strconv.Itoa(x.number), a), hashOf(t.code, strconv.Itoa(x.number), b)), cmp.Compare(a, b))
		})
		for i, k := range ks {
			x.texts = append(x.texts, first[k])
			for _, way := range same[k] {
				x.by[way] = i
			}
		}
		t.pictures = append(t.pictures, x)
	}
	return t, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// writingSitting is how long the page may take a person, in seconds.
const writingSitting = 30 * 60

// seconds is about how long a person needs for a picture: a look at it, then
// each text beside it.
func (x writingRead) seconds() int {
	n := 10
	for _, s := range x.texts {
		n += 3 + len(strings.Fields(s))/5
	}
	return n
}

// page writes the page on which a person says how well the writing of up to
// n pictures was read, as many as fit in one sitting: one file that needs
// nothing from the network. It doesn't say who read what, nowhere in its
// source either.
func (t *writings) page(ctx context.Context, w io.Writer, st *store.Store, run string, n int) (int, error) {
	type text struct {
		N     int
		Lines []string
	}
	type picture struct {
		N     int
		Copy  template.URL
		Texts []text
	}
	copied, err := st.TrialCopied(ctx, run)
	if err != nil {
		return 0, err
	}
	var ids []string
	seconds := 0
	for _, p := range t.pictures {
		if !copied[p.mediaID] {
			continue
		}
		if len(ids) == n || len(ids) > 0 && seconds+p.seconds() > writingSitting {
			break
		}
		ids, seconds = append(ids, p.mediaID), seconds+p.seconds()
	}
	copies, err := st.TrialCopies(ctx, run, ids)
	if err != nil {
		return 0, err
	}
	var ps []picture
	for _, p := range t.pictures {
		b := copies[p.mediaID]
		if b == nil {
			continue
		}
		x := picture{N: p.number, Copy: jpegURL(b)}
		for i, s := range p.texts {
			v := text{N: i + 1}
			for l := range strings.Lines(s) {
				if l = strings.TrimSpace(l); l != "" {
					v.Lines = append(v.Lines, l)
				}
			}
			x.Texts = append(x.Texts, v)
		}
		ps = append(ps, x)
	}
	if len(ps) == 0 {
		return 0, errors.New("no copy of a picture is kept: the run's own reader (models ask --writing) keeps them, and models clear deletes them")
	}
	minutes := max(5, (seconds+299)/300*5)
	return len(ps), writePage(w, writingSheet, logosSheetCSS+writingSheetCSS, writingSheetJS, map[string]any{"Pictures": ps, "Code": t.code, "Minutes": minutes})
}

// score reads the page's line and says how good each reader was: counts only.
func (t *writings) score(w io.Writer, line string) error {
	words := strings.Fields(line)
	if len(words) < 2 {
		return errors.New(`no marks: the page's line looks like "W1A2B3 4ab 7c"`)
	}
	if words[0] != t.code {
		return fmt.Errorf("the line begins with %.10q, but this run's page with %s: score takes the same --models as the page", words[0], t.code)
	}
	pictures := map[int]writingRead{}
	for _, p := range t.pictures {
		pictures[p.number] = p
	}
	marks := map[int]string{}
	erased := 0
	for _, x := range words[1:] {
		at := strings.IndexFunc(x, func(r rune) bool { return r < '0' || r > '9' })
		bad := fmt.Errorf("%.20q isn't a picture's number and a letter for each of its texts", x)
		if at < 1 || strings.Trim(x[at:], "abcd") != "" {
			return bad
		}
		n, err := strconv.Atoi(x[:at])
		if err != nil || marks[n] != "" {
			return bad
		}
		p, ok := pictures[n]
		if !ok {
			erased++
			continue
		}
		if len(p.texts) != len(x[at:]) {
			return bad
		}
		marks[n] = x[at:]
	}
	o := &ew{w: w}
	o.printf("%d pictures marked by a person", len(marks))
	if erased > 0 {
		o.printf("; %d more aren't there any more", erased)
	}
	o.printf("\n\n")
	tb := table(o)
	all := make([]int, len(writingGrades)+2)
	for i := range all {
		all[i] = i
	}
	tb.row(all, "reader", func(i int) string {
		switch i {
		case 0:
			return "pictures"
		case len(writingGrades) + 1:
			return "good enough to find and understand"
		}
		return writingGrades[i-1].name
	})
	for _, way := range t.ways {
		n, got := 0, map[byte]int{}
		for k, m := range marks {
			if i, ok := pictures[k].by[way]; ok {
				n++
				got[m[i]]++
			}
		}
		tb.row(all, way, func(i int) string {
			switch i {
			case 0:
				return strconv.Itoa(n)
			case len(writingGrades) + 1:
				if n == 0 {
					return "-"
				}
				k := got['a'] + got['b']
				lo, hi := likely(k, n)
				return fmt.Sprintf("%.0f%% (%.0f to %.0f)", 100*float64(k)/float64(n), 100*lo, 100*hi)
			}
			return strconv.Itoa(got[writingGrades[i-1].letter])
		})
	}
	tb.end()
	if t.ways[0] != pipeline.TrialToday {
		return o.err
	}
	o.printf("\nbeside today's model, on the same pictures\n")
	tb = table(o)
	beside := []int{0, 1, 2}
	tb.row(beside, "reader", func(i int) string { return []string{"better", "the same", "worse"}[i] })
	for _, way := range t.ways[1:] {
		var c [3]int
		for k, m := range marks {
			a, ok := pictures[k].by[pipeline.TrialToday]
			b, ok2 := pictures[k].by[way]
			if ok && ok2 {
				c[1+cmp.Compare(m[b], m[a])]++
			}
		}
		tb.row(beside, way, func(i int) string { return strconv.Itoa(c[i]) })
	}
	tb.end()
	return o.err
}
