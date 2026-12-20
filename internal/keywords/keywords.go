// Package keywords keeps the keyword variants (the owner, 20 Dec 2026):
// it reads the owner's keyword list (keywords.tsv from the Secret
// keyword-list, never in git), copies it to analysis.keywords, and asks a
// model for the other ways people write each new or changed keyword
// (Iraqi dialect, Arabizi, nicknames, misspellings, Kurdish, hashtags).
// The variants are kept in analysis.keyword_variants for the collectors.
package keywords

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	contracts "github.com/abdullah95k/securebrand-contracts"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// ErrNoList: the list file is not there yet (the Secret not written); the
// job waits for it.
var ErrNoList = errors.New("keywords: the keyword list is not there yet")

// languageRe is a keyword's language: an ISO 639 code, with a subtag for
// the script ("ar-Latn", Arabizi).
var languageRe = regexp.MustCompile(`^[a-z]{2,3}(-[a-z0-9]+)?$`)

// groupRe is what contracts.KeywordID's group may hold
// (contracts.ValidKeywordID): lower-case ASCII letters, digits, - and _.
var groupRe = regexp.MustCompile(`^[a-z0-9_-]+$`)

// Parse reads a keyword list: one keyword per line, "keyword<TAB>language"
// or "keyword<TAB>language<TAB>group". Empty lines and lines starting with
// # are skipped. Without a group, the keyword (folded) is its own group.
// The same keyword ID twice is kept once.
//
// A keyword ID's group must be lower-case ASCII (contracts.ValidKeywordID),
// so a line whose group isn't, or with no group and a keyword that isn't
// one such word (بغداد, "Zain Iraq"), can't have an ID: it is left out,
// and its line number returned in skipped, until the list gives it a
// group. A malformed line is an error. Errors and skipped lines name line
// numbers only (the list is the owner's: its words are never logged).
func Parse(r io.Reader) (list []store.Keyword, skipped []int, err error) {
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimRight(sc.Text(), "\r")
		if n == 1 {
			line = strings.TrimPrefix(line, "\ufeff")
		}
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 2 || len(f) > 3 {
			return nil, nil, fmt.Errorf("keywords: line %d: want keyword<TAB>language[<TAB>group]", n)
		}
		kw := strings.Join(strings.Fields(f[0]), " ")
		lang := strings.ToLower(strings.TrimSpace(f[1]))
		if contracts.FoldKeyword(kw) == "" || !languageRe.MatchString(lang) {
			return nil, nil, fmt.Errorf("keywords: line %d: empty keyword or a language that isn't an ISO 639 code", n)
		}
		group := contracts.FoldKeyword(kw)
		if len(f) == 3 && strings.TrimSpace(f[2]) != "" {
			group = strings.ToLower(strings.TrimSpace(f[2]))
		}
		if !groupRe.MatchString(group) {
			skipped = append(skipped, n)
			continue
		}
		lang = Language(lang)
		id := contracts.KeywordID(group, lang, kw)
		if seen[id] {
			continue
		}
		seen[id] = true
		list = append(list, store.Keyword{ID: id, Keyword: kw, Group: group, Language: lang})
	}
	return list, skipped, sc.Err()
}

// Language writes a language tag as the contract does: the code in lower
// case, a four-letter script subtag capitalised ("ar-Latn").
func Language(tag string) string {
	code, sub, ok := strings.Cut(strings.ToLower(tag), "-")
	if ok && len(sub) == 4 {
		return code + "-" + strings.ToUpper(sub[:1]) + sub[1:]
	}
	if ok {
		return code + "-" + sub
	}
	return code
}

// Load reads the list file; ErrNoList when it doesn't exist.
func Load(path string) ([]store.Keyword, []int, error) {
	f, err := os.Open(path) // #nosec G304 -- operator-named file (analysis.keywords.file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, ErrNoList
	}
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	return Parse(f)
}

// Job keeps the variants.
type Job struct {
	Store     *store.Store
	Providers *registry.Registry
	Pricing   provider.Pricing
	Cfg       config.AnalysisKeywords
	// Allow, when set, checks the budget (the day's and the keywords
	// route's) before a paid call: at the cap, the keywords wait for the
	// next run.
	Allow func(ctx context.Context, route string, est float64) (bool, error)
	// MaxRequests bounds the requests of one run (default 50).
	MaxRequests int

	waiting bool
	skipped string
}

// Stats counts one run.
type Stats struct {
	store.KeywordSync
	// Skipped: lines of the list left out for want of an ASCII group.
	Skipped                    int
	Expanded, Failed, Requests int
}

// lease is how long claimed keywords are held by a run.
const lease = 10 * time.Minute

// Run reads the list, syncs it and runs the keywords that need it. A list
// not there yet, or with no keyword (a bootstrap still writing it: an
// empty list would unlist every keyword), changes nothing. A provider
// that is down, or a budget reached, defers the rest to the next run.
func (j *Job) Run(ctx context.Context) (Stats, error) {
	var st Stats
	list, skipped, err := Load(j.Cfg.File)
	st.Skipped = len(skipped)
	ametrics.Keywords.WithLabelValues("skipped").Set(float64(len(skipped)))
	if s := fmt.Sprint(skipped); len(skipped) > 0 && s != j.skipped {
		// Line numbers only, once per change of the list.
		first := skipped[:min(len(skipped), 20)]
		slog.Warn("analysis: keyword lines left out: no ASCII group for their ID; give them a third column",
			"count", len(skipped), "first_lines", fmt.Sprint(first))
	}
	if err == nil {
		j.skipped = fmt.Sprint(skipped)
	}
	switch {
	case errors.Is(err, ErrNoList):
		if !j.waiting {
			slog.Warn("analysis: keyword list not there yet; keyword variants wait")
			j.waiting = true
		}
		return st, nil
	case err != nil:
		return st, err
	case len(list) == 0:
		slog.Warn("analysis: keyword list is empty; nothing changed")
		return st, nil
	}
	j.waiting = false
	if st.KeywordSync, err = j.Store.SyncKeywords(ctx, list); err != nil {
		return st, err
	}
	if st.Added+st.Relisted+st.Unlisted > 0 {
		slog.Info("analysis: keyword list changed", "added", st.Added, "relisted", st.Relisted, "unlisted", st.Unlisted)
	}
	defer j.gauge(ctx)
	rc := j.Cfg.Route
	if !j.Providers.Available(rc.Provider) {
		slog.Warn("analysis: keyword variants deferred, provider unavailable", "provider", rc.Provider)
		return st, nil
	}
	limit := j.MaxRequests
	if limit <= 0 {
		limit = 50
	}
	for st.Requests < limit && ctx.Err() == nil {
		kws, err := j.Store.ClaimKeywords(ctx, prompt.KeywordsPromptVersion, j.Cfg.PerRequest, lease)
		if err != nil || len(kws) == 0 {
			return st, err
		}
		more, err := j.expand(ctx, kws, &st)
		if err != nil || !more {
			return st, err
		}
	}
	return st, nil
}

// expand runs one request for kws, counting it and its keywords in st. It
// reports false when the run should stop: the budget is reached (the
// keywords are given back) or the request failed (the provider may be
// down: the keywords wait, counted as failed).
func (j *Job) expand(ctx context.Context, kws []store.Keyword, st *Stats) (bool, error) {
	rc := j.Cfg.Route
	ids := make([]string, len(kws))
	in := make([]prompt.KeywordInput, len(kws))
	byReq := make(map[string]string, len(kws))
	for i, k := range kws {
		ids[i] = k.ID
		rid := "k" + strconv.Itoa(i+1)
		in[i] = prompt.KeywordInput{ID: rid, Keyword: k.Keyword, Language: k.Language, Group: k.Group}
		byReq[rid] = k.ID
	}
	req := provider.Request{ID: uuid.NewString(), Model: rc.Model, System: prompt.KeywordsSystem,
		User: prompt.KeywordsUser(in, j.Cfg.MaxVariants), Schema: prompt.KeywordsSchema(), SchemaName: "keyword_variants",
		MaxTokens: rc.MaxTokens, Effort: rc.Effort, Thinking: rc.Thinking}
	// About 25 output tokens a variant.
	est := j.Pricing.Estimate(rc.Model, len(req.System), len(req.User), 0, len(kws)*j.Cfg.MaxVariants*25, false).HitUSD
	if j.Allow != nil {
		ok, err := j.Allow(ctx, core.RouteKeywords, est)
		if err != nil || !ok {
			if err == nil {
				slog.Info("analysis: keyword variants deferred, budget reached")
			}
			return false, errors.Join(err, j.Store.ReleaseKeywords(ctx, ids))
		}
	}
	start := time.Now()
	st.Requests++
	resp, err := j.Providers.Complete(ctx, rc.Provider, req)
	if err != nil {
		ametrics.KeywordRuns.WithLabelValues("failed").Add(float64(len(kws)))
		st.Failed += len(kws)
		slog.Warn("analysis: keyword variants request failed; tried again later", "keywords", len(kws), "err", err)
		return false, j.Store.FailKeywords(ctx, ids)
	}
	cost := j.Pricing.Cost(rc.Model, resp.Usage, false)
	j.record(ctx, req.ID, ids, resp, cost, time.Since(start))
	var got map[string][]prompt.KeywordVariant
	if !resp.Refused {
		got, err = prompt.ParseKeywords(resp.Text, in, j.Cfg.MaxVariants)
		if err != nil {
			slog.Warn("analysis: keyword variants answer unusable; tried again later", "keywords", len(kws), "err", err)
		}
	}
	write := map[string][]store.KeywordVariant{}
	var failed []string
	for rid, id := range byReq {
		vs, ok := got[rid]
		if !ok {
			failed = append(failed, id)
			continue
		}
		out := make([]store.KeywordVariant, len(vs))
		for i, v := range vs {
			out[i] = store.KeywordVariant{ID: v.ID, Spelling: v.Spelling, Language: v.Language, Script: v.Script, Kind: v.Kind,
				Confidence: v.Confidence, Ambiguous: v.Ambiguous}
		}
		write[id] = out
	}
	if len(write) > 0 {
		if _, err := j.Store.WriteKeywordVariants(ctx, prompt.KeywordsPromptVersion, rc.Model, write); err != nil {
			return true, errors.Join(err, j.Store.ReleaseKeywords(ctx, ids))
		}
	}
	ametrics.KeywordRuns.WithLabelValues("expanded").Add(float64(len(write)))
	st.Expanded += len(write)
	if len(failed) > 0 {
		ametrics.KeywordRuns.WithLabelValues("failed").Add(float64(len(failed)))
		st.Failed += len(failed)
		return true, j.Store.FailKeywords(ctx, failed)
	}
	return true, nil
}

// record logs the call as a provider request on the keywords route, so the
// day's spend and the route's budget line include it.
func (j *Job) record(ctx context.Context, id string, ids []string, resp *provider.Response, cost float64, lat time.Duration) {
	rc := j.Cfg.Route
	rid, _ := uuid.Parse(id)
	refs := make([]string, len(ids))
	hashes := make([][]byte, len(ids))
	for i := range ids {
		// Not the keywords themselves: the request log is read by people
		// who don't need the owner's list.
		refs[i], hashes[i] = "keywords:"+strconv.Itoa(i+1), []byte{}
	}
	if err := j.Store.StartRequest(ctx, store.RequestRow{ID: rid, Route: core.RouteKeywords, Lane: core.LaneRealtime, Provider: rc.Provider,
		Model: rc.Model, ContentIDs: refs, InputHashes: hashes, EstCostUSD: cost}); err != nil {
		slog.Warn("analysis: keyword variants request not recorded", "err", err)
		return
	}
	if _, err := j.Store.WriteResults(ctx, nil, store.RequestOutcome{ID: rid, Provider: rc.Provider, Model: rc.Model,
		Usage:   [4]int{resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Usage.CacheReadTokens, resp.Usage.CacheWriteTokens},
		CostUSD: cost, LatencyMS: int(lat.Milliseconds())}); err != nil {
		slog.Warn("analysis: keyword variants request not closed", "err", err)
	}
	ametrics.CostUSD.WithLabelValues(rc.Model, core.RouteKeywords).Add(cost)
}

// gauge updates the listed and pending counts.
func (j *Job) gauge(ctx context.Context) {
	listed, pending, err := j.Store.KeywordCounts(ctx, prompt.KeywordsPromptVersion)
	if err != nil {
		return
	}
	ametrics.Keywords.WithLabelValues("listed").Set(float64(listed))
	ametrics.Keywords.WithLabelValues("pending").Set(float64(pending))
}
