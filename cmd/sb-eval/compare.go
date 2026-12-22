package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/eval"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/openaicompat"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	speechcut "github.com/abdullah95k/securebrand-microservices-analysis/internal/speech"
)

// embedKeyEnv holds a hosted embedding API's key: never a flag, which other
// users of the machine can read.
const embedKeyEnv = "SB_EVAL_EMBED_API_KEY" // #nosec G101 -- the variable's name

// appendTo opens an output file outside the repository, for the owner only.
func appendTo(path string) (*os.File, error) {
	if err := refuseRepoPath(path); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- operator-named file
}

// speech sends the clips to a speech-to-text server and keeps what it wrote.
func speech(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("speech", flag.ExitOnError)
	cfgPath := fs.String("config", os.Getenv(config.ConfigEnv), "config file(s) with analysis.providers (with --provider)")
	clipsPath := fs.String("clips", "", "clips file (JSON lines: id, audio, text, names, group, seconds)")
	out := fs.String("out", "", "transcripts file to append to")
	prov := fs.String("provider", "", "speech-to-text provider in analysis.providers")
	url := fs.String("url", "", "instead of --provider: a server of our own, e.g. http://127.0.0.1:8000/v1")
	model := fs.String("model", "", "with --url: the model's name on that server")
	system := fs.String("system", "", "name in the report (default: the provider, or the model)")
	lang := fs.String("language", "ar", "language told to the server (\"\" = it decides)")
	parallel := fs.Int("parallel", 1, "clips at once")
	timeout := fs.Duration("timeout", 10*time.Minute, "with --url: longest wait for one clip")
	split := fs.Int("split", 0, "send the sound in pieces of at most this many seconds, as analysis.media.video.stt_split_seconds does (34 for Cohere Transcribe 2.0; 0 = whole)")
	ffmpeg := fs.String("ffmpeg", "ffmpeg", "with --split: the ffmpeg program")
	_ = fs.Parse(args)
	if *clipsPath == "" || *out == "" || (*prov == "") == (*url == "") || (*url != "" && *model == "") {
		return fmt.Errorf("--clips, --out and one of --provider or --url with --model are required")
	}
	if err := refuseRepoPath(*clipsPath); err != nil {
		return err
	}
	clips, err := readClips(*clipsPath)
	if err != nil {
		return err
	}
	name := *system
	var stt provider.Transcriber
	if *url != "" {
		stt = openaicompat.New(openaicompat.Config{Name: "own", BaseURL: *url, TranscribeModel: *model, Timeout: *timeout})
		if name == "" {
			name = *model
		}
	} else {
		cfg, err := loadConfig(*cfgPath)
		if err != nil {
			return err
		}
		providers, err := registry.New(cfg.Analysis.Providers)
		if err != nil {
			return err
		}
		var ok bool
		if stt, ok = providers.Transcriber(*prov); !ok {
			return fmt.Errorf("provider %q isn't configured, has no key, or has no speech-to-text", *prov)
		}
		if name == "" {
			name = *prov
		}
	}
	if *split != 0 && (*split < 20 || *split > 35) {
		return fmt.Errorf("--split must be 0 or from 20 to 35")
	}
	pieces := &splitter{Transcriber: stt, ffmpeg: *ffmpeg, seconds: *split}
	if *split > 0 {
		stt = pieces
	}
	f, err := appendTo(*out)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	fmt.Printf("sending %d clips to %s...\n", len(clips), name)
	start := time.Now()
	failed, err := eval.Transcribe(ctx, clips, filepath.Dir(*clipsPath), name, *lang, *parallel, stt, json.NewEncoder(f))
	if err != nil {
		return err
	}
	if *split > 0 {
		fmt.Printf("pieces: %d sent, %d of them at the text limit, %d skipped (silent or too short)\n", pieces.sent.Load(), pieces.atLimit.Load(), pieces.skipped.Load())
	}
	fmt.Printf("done in %s, %d failed; next: sb-eval speech-report --clips %s %s\n", time.Since(start).Round(time.Second), failed, *clipsPath, *out)
	return nil
}

// splitter sends each clip in pieces, exactly as the media workers do.
type splitter struct {
	provider.Transcriber
	ffmpeg                 string
	seconds                int
	sent, skipped, atLimit atomic.Int64
}

func (s *splitter) Transcribe(ctx context.Context, audio []byte, _, language string) (string, error) {
	text, n, err := speechcut.Transcribe(ctx, s.Transcriber, s.ffmpeg, audio, language, s.seconds)
	s.sent.Add(int64(n.Sent))
	s.skipped.Add(int64(n.Skipped))
	s.atLimit.Add(int64(n.AtLimit))
	return text, err
}

func readClips(path string) ([]eval.Clip, error) {
	clips, err := eval.ReadLines[eval.Clip](path)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for i, c := range clips {
		if c.ID == "" || c.Audio == "" || seen[c.ID] {
			return nil, fmt.Errorf("%s: clip %d (id %q) has no id or audio, or its id is used twice", path, i+1, c.ID)
		}
		seen[c.ID] = true
	}
	if len(clips) == 0 {
		return nil, fmt.Errorf("%s: no clips", path)
	}
	return clips, nil
}

func speechReport(args []string) error {
	fs := flag.NewFlagSet("speech-report", flag.ExitOnError)
	clipsPath := fs.String("clips", "", "clips file")
	_ = fs.Parse(args)
	if *clipsPath == "" || fs.NArg() == 0 {
		return fmt.Errorf("usage: sb-eval speech-report --clips FILE transcripts.jsonl [more.jsonl...]")
	}
	clips, err := readClips(*clipsPath)
	if err != nil {
		return err
	}
	var ts []eval.Transcript
	for _, p := range fs.Args() {
		t, err := eval.ReadLines[eval.Transcript](p)
		if err != nil {
			return err
		}
		ts = append(ts, t...)
	}
	eval.WriteSpeechReport(os.Stdout, eval.ScoreSpeech(clips, ts))
	fmt.Println("\nA difference is real when its interval leaves out zero. The servers' own intervals can overlap all the same.")
	return nil
}

// retrieval scores an embedding model on labelled pairs.
func retrieval(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("retrieval", flag.ExitOnError)
	pairsPath := fs.String("pairs", "", "pairs file (JSON lines: id, a, b, same = story | topic | different)")
	out := fs.String("out", "", "scores file to append to; the report shows every model in it")
	url := fs.String("url", "", "server: http://host for tei, http://host/v1 for openai")
	api := fs.String("api", "tei", "tei (text-embeddings-inference) | openai (key in "+embedKeyEnv+", hosted APIs only)")
	model := fs.String("model", "", "the model's name on the server")
	name := fs.String("name", "", "name in the report (default: --model)")
	dims := fs.Int("dims", 0, "with --api openai: vector length to ask for (0 = the model's own)")
	prefix := fs.String("query-prefix", "", "instruction before the question in the search, for models that want one")
	batch := fs.Int("batch", 32, "texts per request")
	timeout := fs.Duration("timeout", 10*time.Minute, "longest wait for one request")
	_ = fs.Parse(args)
	if *pairsPath == "" || *out == "" || *url == "" || *model == "" {
		return fmt.Errorf("--pairs, --out, --url and --model are required")
	}
	if err := refuseRepoPath(*pairsPath); err != nil {
		return err
	}
	pairs, err := eval.ReadLines[eval.Pair](*pairsPath)
	if err != nil {
		return err
	}
	if *name == "" {
		*name = *model
	}
	hc := &http.Client{Timeout: *timeout}
	var e eval.Embedder
	switch *api {
	case "tei":
		e = &embed.Client{URL: *url, HTTP: hc}
	case "openai":
		e = &embed.OpenAI{BaseURL: *url, APIKey: os.Getenv(embedKeyEnv), Model: *model, Dims: *dims, HTTP: hc}
	default:
		return fmt.Errorf("--api %q: want tei or openai", *api)
	}
	s, err := eval.Retrieval(ctx, *name, e, pairs, *prefix, *batch)
	if err != nil {
		return err
	}
	f, err := appendTo(*out)
	if err != nil {
		return err
	}
	if err := json.NewEncoder(f).Encode(s); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	all, err := eval.ReadLines[eval.RetrievalScores](*out)
	if err != nil {
		return err
	}
	eval.WriteRetrievalReport(os.Stdout, all)
	fmt.Println("\nModels whose same-story intervals overlap are tied. Compare only rows made from the same pairs file.")
	return nil
}

// classify labels the gold set's comments with a classifier server.
func classify(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("classify", flag.ExitOnError)
	gold := fs.String("gold", "", "labelled gold file")
	out := fs.String("out", "", "results file to append to")
	url := fs.String("url", "", "classifier server, e.g. http://127.0.0.1:8000")
	rc := eval.RunConfig{Provider: "classifier"}
	fs.StringVar(&rc.Model, "model", "", "the classifier's name in the report")
	fs.IntVar(&rc.GroupSize, "group", 32, "comments per request")
	fs.BoolVar(&rc.MaskPII, "mask-pii", true, "mask phones and e-mails, as production does")
	timeout := fs.Duration("timeout", 2*time.Minute, "longest wait for one request")
	limit := fs.Int("limit", 0, "only the first N labelled items (0 = all)")
	_ = fs.Parse(args)
	if *gold == "" || *out == "" || *url == "" || rc.Model == "" {
		return fmt.Errorf("--gold, --out, --url and --model are required")
	}
	items, err := eval.ReadItems(*gold)
	if err != nil {
		return err
	}
	items = eval.Labelled(items)
	if *limit > 0 && *limit < len(items) {
		items = items[:*limit]
	}
	f, err := appendTo(*out)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	c := &eval.Classifier{URL: strings.TrimRight(*url, "/"), HTTP: &http.Client{Timeout: *timeout}}
	if err := eval.RunClassifier(ctx, c, items, rc, json.NewEncoder(f)); err != nil {
		return err
	}
	fmt.Printf("results appended to %s. Next: sb-eval report --gold %s %s\n", *out, *gold, *out)
	return nil
}
