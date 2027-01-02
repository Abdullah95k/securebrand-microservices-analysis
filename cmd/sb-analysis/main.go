// Command sb-analysis is SecureBrand's content analysis service
// (docs/design/analysis-service.md).
//
//	sb-analysis [run] [--roles ingest,pipeline,media,relay,rollup,embed,vectors]
//	sb-analysis migrate
//	sb-analysis entities import [--file f.yaml] | review | resolve | merge | track | curate | names | brands | brand
//	sb-analysis sources monitor --client c --source fb:page:1
//	sb-analysis reanalyze [filters] [--dry-run] [--max-usd N]
//	sb-analysis replay-failed [--route r]
//	sb-analysis agent-role --client c --name "Client" --role sb_agent_c --password-file f
//	sb-analysis rollups recompute --day 2026-11-01
//	sb-analysis topics find <words> | list | approve | rename | merge | reject | curate | import | rest
//	sb-analysis authors list | mark --key k --as bot|human|none --by name [--note why] | log | score
//	sb-analysis kafka-topics [--partitions-cap n] [--replicas n]
//	sb-analysis erasures list | apply --request id --yes-delete
//	sb-analysis dialect train [--days 90] [--estimate] [--dry-run] | models
//	sb-analysis vectors check --url http://localhost:8080 [--questions 1500] [--max-usd 0.5]
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/httpserver"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/httpx"
	plog "github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/log"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/pg"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/run"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/s3x"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func main() {
	httpx.CheckShared()
	args := os.Args[1:]
	cmd := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "run":
		err = runService(args)
	case "migrate":
		err = migrateCmd(args)
	case "entities":
		err = entitiesCmd(args)
	case "sources":
		err = sourcesCmd(args)
	case "reanalyze":
		err = reanalyzeCmd(args)
	case "replay-failed":
		err = replayCmd(args)
	case "agent-role":
		err = agentRoleCmd(args)
	case "rollups":
		err = rollupsCmd(args)
	case "topics":
		err = topicsCmd(args)
	case "authors":
		err = authorsCmd(args)
	case "kafka-topics":
		err = kafkaTopicsCmd(args)
	case "erasures":
		err = erasuresCmd(args)
	case "batches":
		err = batchesCmd(args)
	case "stats":
		err = statsCmd(args)
	case "media-retry":
		err = mediaRetryCmd(args)
	case "keywords":
		err = keywordsCmd(args)
	case "faces":
		err = facesCmd(args)
	case "dialect":
		err = dialectCmd(args)
	case "models":
		err = modelsCmd(args)
	case "media-compare":
		err = mediaCompareCmd(args)
	case "speech-compare":
		err = speechCompareCmd(args)
	case "logos":
		err = logosCmd(args)
	case "specialists":
		err = specialistsCmd(args)
	case "server-load":
		err = serverLoadCmd(args)
	case "marks":
		err = marksCmd(args)
	case "places":
		err = placesCmd(args)
	case "client-sources":
		err = clientSourcesCmd(args)
	case "tracked-names":
		err = trackedNamesCmd(args)
	case "past-readings":
		err = pastReadingsCmd(args)
	case "second-readings":
		err = secondReadingsCmd(args)
	case "full-read":
		err = fullReadCmd(args)
	case "comments":
		err = commentsCmd(args)
	case "vectors":
		err = vectorsCmd(args)
	case "help", "-h", "--help":
		fmt.Println(usage)
		return
	default:
		err = fmt.Errorf("unknown command %q\n%s", cmd, usage)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "sb-analysis:", err)
		os.Exit(1)
	}
}

const usage = `usage: sb-analysis [run|migrate|entities|sources|reanalyze|replay-failed|agent-role|rollups|topics|authors|kafka-topics|erasures|batches|stats|media-retry|keywords|faces|dialect|client-sources|tracked-names|past-readings|second-readings|full-read|comments|models|media-compare|speech-compare|logos|marks|places|server-load|specialists] [flags]
  run            run the service (--roles ingest,pipeline,media,relay,rollup,embed,vectors; default all)
  migrate        apply the analysis migrations
  entities       import [--file f] | review [--min-seen n] | resolve --norm n --type t --action accept|merge|reject [--entity-id id] [--name n]
                 | merge --from id --into id | track --client c --entity id [--role own|competitor|watch] | curate (decide candidates now)
                 | names [--days 7] [--limit 50000]: how many names without an entity ID stand in their text (counts only, read-only);
                   --archive --from 2026-11-01 --until 2026-12-01 [--sample 20] [--rows N] over the platform's ClickHouse
                 | brands [--state s] [--show]: the brands the portal follows; their names only to a terminal (read-only)
                 | brand --ref r --entity-id id | --new | --refuse: our team's decision about one
  sources        monitor --client c --source fb:page:123
  reanalyze      --since 2026-10-01 --until ... --platform --source --entity --model --taxonomy-not --sample 0.1 --limit n --route r [--taken] [--dry-run] [--max-usd n]
  replay-failed  [--route r] [--reason TEXT] [--since 24h] [--limit n] [--count] items given up, put back in the queue (--count: only counted)
  agent-role     --client id --name "Name" --role sb_agent_x --password-file /run/secrets/f
  rollups        recompute --day YYYY-MM-DD
  server-load    [--provider textserver] [--model M] [--at-once 4,8,16,32] [--rounds 3] [--comments 20] [--skip-empty] [--need N]: how much a
                 model server of our own reads, with the comments' real instructions and made-up comments; nothing stored, no money
                 --pictures [--days 3]: instead, with the pictures' instructions and our own stored pictures, which go to that server alone
  specialists    --run r [--rerank MODEL,MODEL] [--max-usd 1]: on the texts of a trial of models, what topics by vectors and by a reranker, and names
                 by our own list, find of what today's model finds; paid, counts only
                 --teachers MODEL[@EFFORT],...: instead, the topics that open models name, each and every two together; --names-only: names alone, free
  topics         find <words, any language> | list [--status candidate|active|merged|rejected|all] [--min-seen n]
                 | approve --id t [--en --ar --parent p]
                 | rename --id t --en .. --ar .. | merge --from t --into t | reject --id t | curate | import --file f.yaml
                 | compare [--comments 400] [--posts 100] [--days 3] [--seed 1] [--max-usd 1]: how far readings differ when the
                 request lists the topic IDs less often (analysis.topics.schema_ids); paid calls, nothing stored; counts only
                 | rest [--days 21]: how many topics few texts carry (analysis.topics.rest would take them off the list); counts only
  full-read      add [--replace] < list | clear | count [--days 30]: the accounts and posts whose comments are all read
                 (analysis.comments.full), one "account <id>" or "post <id>" a line; what reading them costs. Counts only
  comments       stored [--sample 0.5]: what this database keeps about comments, how long after their text those set aside are
                 still read, and its largest tables; over a sample of the pages (counts only, read-only)
  authors        list [--all] [--limit n] | mark --key hex --as bot|human|none --by name [--note why] [--platform facebook]
                 | log [--key hex] | score
  kafka-topics   create the analysis's own Kafka topics (content.*, analysis.*), never fbs's [--partitions-cap n] [--replicas n]
  erasures       list | apply --request id --yes-delete (deletes only on this explicit order; see analysis.erasure.mode)
  batches        [--since 24h] the open and recent provider batches, with the provider's status and counts (read-only)
  stats          [--since 24h] per platform: items ingested, analysed, waiting, failed; media announced, analysed, skipped, acknowledged (read-only)
  media-retry    --reason TEXT [--platform P] [--since 120h] [--min-left 6h] [--apply] media files failed for a reason, put back to be tried again while their files last (counts only without --apply)
  keywords       discovered [--days 8] the keyword list that grows (REQ-027): days counted, discovered terms per group and state (counts only, read-only)
                 pin|block|unpin|unblock [--group G] [--language L] TERM: a person's override, which always wins over the model
  faces          health [--url U] | bench --dir D [--url U] [--repeat 3] [--concurrency 1]: the face server (REQ-028); timings and
                 counts only (images read, never changed; nothing stored)
                 | person-add --name N [--entity E] | link (--group G | --face F) --person P
                 | define (--group G | --face F) --name N [--entity E] [--account A] | merge --group G --into H
                 | merge-persons --person P --into-person Q | not-a-face --face F | unlink (--group G | --face F --person P)
                 | move --face F [--from-group G | --from-person P] (--into H | --new | --into-person Q)
                 | accept|reject --proposal X | seed --account A (--person P | --name N) | erase-person --person P --yes-delete
                 | undo --action ID: face actions (F3b), each with --by NAME [--note why] [--id ID], kept and undoable
                 | proposals [--kind merge|possible_match|seed|confirm_link] | show (--group G | --person P) | log [--limit n]
                 | calibrate [--embedder E] [--pairs 5000]: the thresholds' error rates on labelled faces (read-only)
                 | compare [--sample 1] [--faces 20000] [--people FILE] [--url U]: face models side by side on a sample of the
                 stored crops (D-133), in the test's own tables; counts only
  dialect        train [--days 90] [--until D] [--kinds comment,post] [--max-rows-read N] [--rows-per-hour N] [--estimate] [--dry-run]:
                 the local dialect detector (D-101 L2) from the AI's labels in the platform's ClickHouse (the Secret
                 clickhouse-ro's keys in the environment), kept in analysis.dialect_models; counts only
                 | models [--limit 10]: the models kept
  client-sources report [--days 30] [--cost-days 7]: the portal's organisation sets (D-102), per organisation and in
                 total: pages listed, with comments, ours already, comments and posts a day from the comment network,
                 and the estimated AI cost a day at real-time prices (read-only; counts only, never a page ID)
  second-readings [--platform CODE --apply]: the posts that wait and were read already, by platform; --apply takes the old ones whose
                 text changed since off the list (D-234: nothing is judged twice); the posts and their readings stay; counts only
  tracked-names  report [--days 7] [--cost-days 7] [--price USD] [--limit 50] [--texts FILE|-]: what reading every comment that holds
                 a name the portal's organisations follow would add and cost (D-112), in total and by a name's place in
                 the list (read-only; counts only, never a name); --texts counts over comment texts, one a line;
                 --archive --from 2026-11-01 --until 2026-12-01 [--sample 100] [--rows N] over the platform's ClickHouse
  past-readings  copy --from 2026-11-01 --until 2026-12-01 [--step N] [--rows-per-hour N] [--dry-run]: the readings the AI made
                 before this database began, from the platform's ClickHouse into analysis.past_readings, for the items that
                 come in again unchanged (analysis.past_readings); counts only
                 | names [--apply]: the entities those readings carry the IDs of, against today's list; --apply brings
                 them back, before the readings are taken; counts only
                 | refused --show-names: those that stay out as a name of theirs was refused since (names, to a terminal only)
                 | refused --accept <entity ID>[,<entity ID>]: a person brings these back
                 | topics [--from 2026-11-01] [--until 2026-12-20] [--min-readings 20] [--daily-usd 18] [--apply]: the topics
                 decided before then, from ClickHouse, against today's list, and what the longer list costs; --apply
                 brings them back; counts only
                 | report: how many are held and how many were taken (read-only)
  models         ask --run r --models "MODEL[@EFFORT][+single][:TEXTS],..." [--comments 600] [--posts 400] [--max-usd 15] | report --run r
                 | sheet --run r --models "MODEL,MODEL" [--texts 200] | score ... "CODE 1A 2= 3B 4x": other models beside today's
                 on the same texts. ask makes paid calls, up to a limit of its own over all runs, and keeps the readings in
                 tables of its own; report prints counts only; sheet prints the page on which a person marks the better
                 reading (the only one with texts: > models-sheet.html, never in chats or git); score counts the marks
  media-compare  report [--model m]: how far a second model agrees with today's on the same images (D-108,
                 analysis.media.compare; read-only; counts and scores only)
                 | covers [--posts 150] [--max-usd 1]: what a post's cover still gives when it is read in its video's request
                 (analysis.media.video.with_cover): paid calls, inside the day's budget; stores no reading; counts only
  speech-compare report | sheet | score "1A 2= 3B 4x" [--model m]: a second speech model beside today's on the same videos
                 (analysis.media.video.compare; read-only): report prints counts and speeds; sheet prints the page on
                 which a person marks the better text (the only one with what was said: > speech-sheet.html, never in
                 chats or git); score says from the marks how often each model won and whether that decides it
  logos run | report | sheet | score "CODE 1+0 2.1+1 g1s" | clear --run r: the test of the logo finder on at most 500 of our own pictures; no AI provider, no cost
  places sheet > places.html | score "places-1 handle=1243:17+1+2": a person's check of the places our rules give accounts (D-101);
                 sheet reads the platform's ClickHouse and holds account details (never in chats or git), score prints counts only`

// withApp loads the config (flags parsed into fs first), opens the
// analysis database and runs fn.
func withApp(name string, args []string, fs *flag.FlagSet, fn func(context.Context, *app.App) error) error {
	if fs == nil {
		fs = flag.NewFlagSet(name, flag.ExitOnError)
	}
	cfg := config.MustLoadFromFlags(fs, args)
	plog.Setup("sb-analysis", cfg.Log.Level, cfg.Log.Format)
	ctx := context.Background()
	db, err := pg.Open(ctx, analysisDSN(cfg), cfg.Analysis.Postgres.MaxConns)
	if err != nil {
		return err
	}
	defer db.Close()
	kc, err := app.KafkaClient(cfg, "-analysis")
	if err != nil {
		return err
	}
	a, err := app.New(ctx, cfg, db, kc)
	if err != nil {
		return err
	}
	return fn(ctx, a)
}

// analysisDSN is the analysis database: analysis.postgres.dsn, else the
// shared postgres settings (a DSN, or host, port, user... parts).
func analysisDSN(cfg *config.Config) string {
	if cfg.Analysis.Postgres.DSN != "" {
		return cfg.Analysis.Postgres.DSN
	}
	return cfg.Postgres.ConnString()
}

// migrateWait is how long the migrate hook waits for a free database
// connection (the shared database full, PgBouncer's pool busy) before it
// fails: a failed hook blocks the deployment, so it waits out a full
// database rather than give up after two minutes.
const migrateWait = 30 * time.Minute

// migrateCmd applies the analysis migrations. It reads the config and opens
// Postgres, nothing else: no Kafka, Valkey, S3 or AI provider setting is
// used, so a problem with one of those can't block the database step (the
// chart runs it as a hook before every install and upgrade).
func migrateCmd(args []string) error {
	cfg := config.MustLoadFromFlags(flag.NewFlagSet("migrate", flag.ExitOnError), args)
	plog.Setup("sb-analysis", cfg.Log.Level, cfg.Log.Format)
	ctx := context.Background()
	deadline := time.Now().Add(migrateWait)
	db, err := pg.OpenPatient(ctx, analysisDSN(cfg), 2, migrateWait)
	if err != nil {
		return err
	}
	defer db.Close()
	// A query can still find the pool full (query_wait_timeout): each
	// migration is its own transaction, so running them again is safe.
	if err := pg.Retry(ctx, "migrate", time.Until(deadline), func(ctx context.Context) error {
		return store.Migrate(ctx, db)
	}); err != nil {
		return err
	}
	fmt.Println("analysis migrations applied")
	return nil
}

func runService(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	roles := fs.String("roles", strings.Join(app.Roles, ","), "comma-separated roles to run: "+strings.Join(app.Roles, ", "))
	migrate := fs.Bool("migrate", true, "apply the analysis migrations at start")
	return withApp("run", args, fs, func(ctx context.Context, a *app.App) error {
		cfg := a.Cfg
		rs := strings.Split(*roles, ",")
		// The probes are answered from the first moment: until Prepare and the
		// roles are done the service is alive, not ready.
		ops := httpserver.NewOps(cfg.HTTP.OpsAddr)
		ops.AddCheck("postgres", a.DB.Ping)
		started := ops.Starting()
		return run.Group(ctx, ops.Run, func(ctx context.Context) error {
			for _, r := range rs {
				if strings.TrimSpace(r) == "media" && cfg.Analysis.Media.Enabled {
					s3, err := s3x.Open(ctx, cfg.S3.Endpoint, cfg.S3.AccessKey, cfg.S3.SecretKey, cfg.S3.Region, cfg.S3.UseSSL)
					if err != nil {
						return err
					}
					a.S3 = s3
				}
			}
			if err := a.Prepare(ctx, *migrate); err != nil {
				return err
			}
			fns, err := a.Components(ctx, trim(rs))
			if err != nil {
				return err
			}
			defer func() {
				if a.Producer != nil {
					a.Producer.Close()
				}
			}()
			slog.Info("sb-analysis starting", "roles", rs, "inputs", cfg.Analysis.Inputs)
			// Roles that are switched off give nothing to run: the pod stays.
			comps := []run.Func{func(ctx context.Context) error { <-ctx.Done(); return nil }}
			for _, f := range fns {
				comps = append(comps, f)
			}
			started()
			return run.Group(ctx, comps...)
		})
	})
}

func trim(xs []string) []string {
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func entitiesCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("entities: want import, review, resolve, merge, track, curate, names, brands or brand")
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "names":
		return entityNamesCmd(args)
	case "brands":
		return entityBrandsCmd(args)
	case "brand":
		return entityBrandCmd(args)
	}
	fs := flag.NewFlagSet("entities "+sub, flag.ExitOnError)
	file := fs.String("file", "", "YAML file in the format of configs/analysis/entities.seed.yaml (\"\" = the built-in seed)")
	minSeen := fs.Int("min-seen", 20, "review: candidates seen at least this often")
	norm := fs.String("norm", "", "resolve: candidate (normalised name, as review prints it)")
	typ := fs.String("type", "", "resolve: candidate type")
	action := fs.String("action", "", "resolve: accept, merge or reject")
	entityID := fs.String("entity-id", "", "resolve: new id (accept) or existing id (merge)")
	name := fs.String("name", "", "resolve accept: canonical name")
	from := fs.String("from", "", "merge: entity merged away")
	into := fs.String("into", "", "merge: entity kept")
	client := fs.String("client", "", "track: client id")
	role := fs.String("role", "own", "track: own, competitor or watch")
	return withApp("entities", args, fs, func(ctx context.Context, a *app.App) error {
		switch sub {
		case "import":
			seed, err := entities.LoadSeed(*file)
			if err != nil {
				return err
			}
			source := "owner"
			if *file == "" {
				source = "seed"
			}
			n, err := a.Store.ImportSeed(ctx, seed, source)
			if err != nil {
				return err
			}
			fmt.Printf("imported %d entities\n", n)
		case "review":
			rows, err := a.Store.PendingCandidates(ctx, *minSeen, 200)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "SEEN\tTYPE\tNORM\tAS WRITTEN\tLAST SEEN (Iraq time)")
			for _, r := range rows {
				_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", r.Seen, r.Type, r.Norm, r.Surface, r.LastSeen.In(a.Store.Loc).Format("2006-01-02 15:04"))
			}
			return w.Flush()
		case "resolve":
			if err := a.Store.ResolveCandidate(ctx, *norm, *typ, *action, *entityID, *name); err != nil {
				return err
			}
			fmt.Println("done")
		case "merge":
			if *from == "" || *into == "" {
				return fmt.Errorf("merge needs --from and --into")
			}
			if err := a.Store.MergeEntity(ctx, *from, *into); err != nil {
				return err
			}
			fmt.Println("merged")
		case "curate":
			if err := a.RefreshEntities(ctx); err != nil {
				return err
			}
			n, err := a.EntityCurator().Run(ctx)
			if err != nil {
				return err
			}
			fmt.Printf("%d candidates decided\n", n)
		case "track":
			if *client == "" || *entityID == "" {
				return fmt.Errorf("track needs --client and --entity-id")
			}
			return a.Store.TrackEntity(ctx, *client, *entityID, *role)
		default:
			return fmt.Errorf("entities: unknown subcommand %q", sub)
		}
		return nil
	})
}

func sourcesCmd(args []string) error {
	if len(args) == 0 || args[0] != "monitor" {
		return fmt.Errorf("sources: want monitor")
	}
	fs := flag.NewFlagSet("sources monitor", flag.ExitOnError)
	client := fs.String("client", "", "client id")
	source := fs.String("source", "", "source id, e.g. fb:page:123")
	return withApp("sources", args[1:], fs, func(ctx context.Context, a *app.App) error {
		if *client == "" || *source == "" {
			return fmt.Errorf("needs --client and --source")
		}
		return a.Store.MonitorSource(ctx, *client, *source)
	})
}

func reanalyzeCmd(args []string) error {
	fs := flag.NewFlagSet("reanalyze", flag.ExitOnError)
	var f store.ReanalyzeFilter
	since := fs.String("since", "", "items created on or after this day (YYYY-MM-DD, Iraq time)")
	until := fs.String("until", "", "items created before this day")
	fs.StringVar(&f.Platform, "platform", "", "platform (facebook, ...)")
	fs.StringVar(&f.SourceID, "source", "", "source id")
	fs.StringVar(&f.EntityID, "entity", "", "items mentioning this entity")
	fs.StringVar(&f.Model, "model", "", "items whose current analysis used this model")
	fs.StringVar(&f.TaxonomyNot, "taxonomy-not", "", "items analysed with another taxonomy version")
	fs.BoolVar(&f.Taken, "taken", false, "items whose current analysis is a past reading they took (past-readings)")
	fs.Float64Var(&f.Sample, "sample", 0, "share of matching items (0..1)")
	fs.IntVar(&f.Limit, "limit", 100000, "at most this many items")
	route := fs.String("route", "", "route to analyse them on (default: their kind's route)")
	dry := fs.Bool("dry-run", false, "only count items and estimate the cost")
	maxUSD := fs.Float64("max-usd", 0, "refuse when the estimate exceeds this (0 = no cap)")
	return withApp("reanalyze", args, fs, func(ctx context.Context, a *app.App) error {
		loc := a.Store.Loc
		var err error
		if f.Since, err = day(*since, loc); err != nil {
			return err
		}
		if f.Until, err = day(*until, loc); err != nil {
			return err
		}
		items, err := a.Store.SelectForReanalysis(ctx, f)
		if err != nil {
			return err
		}
		byRoute := map[string][]core.Item{}
		for _, it := range items {
			r := *route
			if r == "" {
				r = core.RouteComment
				if it.Kind == core.KindPost {
					r = core.RoutePost
				}
			}
			byRoute[r] = append(byRoute[r], it)
		}
		total := 0.0
		for r, its := range byRoute {
			rc, ok := a.Cfg.Analysis.Routes[r]
			if !ok {
				return fmt.Errorf("route %q not configured", r)
			}
			// Per-item estimate on the batch lane: about 450 bytes of text
			// and the default output per item; the cached prompt is shared
			// by a request's items and left out.
			est := a.Pipeline.Pricing.Estimate(rc.Model, 0, 450, 0, pipeline.DefaultOutPerItem, true).HitUSD * float64(len(its))
			total += est
			fmt.Printf("%-10s %-20s %8d items  ~$%.2f\n", r, rc.Model, len(its), est)
		}
		fmt.Printf("total ~$%.2f\n", total)
		if *maxUSD > 0 && total > *maxUSD {
			return fmt.Errorf("estimate $%.2f exceeds --max-usd %.2f", total, *maxUSD)
		}
		if *dry {
			return nil
		}
		for r, its := range byRoute {
			n, err := a.Store.Enqueue(ctx, its, r, core.LaneBatch, core.PriorityBackground, "reanalysis")
			if err != nil {
				return err
			}
			fmt.Printf("queued %d on %s\n", n, r)
		}
		return nil
	})
}

func day(s string, loc *time.Location) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return time.ParseInLocation("2006-01-02", s, loc)
}

func replayCmd(args []string) error {
	fs := flag.NewFlagSet("replay-failed", flag.ExitOnError)
	route := fs.String("route", "", "only this route")
	reason := fs.String("reason", "", "only items whose last error contains this text, e.g. \"credit balance\"")
	since := fs.Duration("since", 0, "only items given up this long ago or later (default: all)")
	count := fs.Bool("count", false, "only count them")
	limit := fs.Int("limit", 10000, "at most this many items")
	return withApp("replay-failed", args, fs, func(ctx context.Context, a *app.App) error {
		f := store.DeadFilter{Route: *route, Reason: *reason}
		if *since > 0 {
			f.FailedSince = time.Now().Add(-*since)
		}
		if *count {
			n, err := a.Store.CountFailed(ctx, f)
			if err != nil {
				return err
			}
			fmt.Printf("%d items given up; none changed (leave --count out to requeue them)\n", n)
			return nil
		}
		n, err := a.Store.ReplayFailed(ctx, f, *limit)
		if err != nil {
			return err
		}
		fmt.Printf("requeued %d items\n", n)
		return nil
	})
}

func agentRoleCmd(args []string) error {
	fs := flag.NewFlagSet("agent-role", flag.ExitOnError)
	client := fs.String("client", "", "client id")
	name := fs.String("name", "", "client display name")
	role := fs.String("role", "", "database login role to create (e.g. sb_agent_acme)")
	pwFile := fs.String("password-file", "", "file holding the role's password (never pass it as an argument)")
	timeout := fs.Duration("statement-timeout", store.DefaultAgentLimits.StatementTimeout, "query time limit")
	return withApp("agent-role", args, fs, func(ctx context.Context, a *app.App) error {
		if *client == "" || *role == "" || *pwFile == "" {
			return fmt.Errorf("needs --client, --role and --password-file")
		}
		pw, err := os.ReadFile(*pwFile) // #nosec G304 -- operator-named secret file
		if err != nil {
			return err
		}
		l := store.DefaultAgentLimits
		l.StatementTimeout = *timeout
		if *name == "" {
			*name = *client
		}
		if err := a.Store.CreateAgentRole(ctx, *client, *name, *role, strings.TrimSpace(string(pw)), l); err != nil {
			return err
		}
		fmt.Printf("role %s ready: read-only, views of schema agent, client %s\n", *role, *client)
		return nil
	})
}

func rollupsCmd(args []string) error {
	if len(args) == 0 || args[0] != "recompute" {
		return fmt.Errorf("rollups: want recompute --day YYYY-MM-DD")
	}
	fs := flag.NewFlagSet("rollups recompute", flag.ExitOnError)
	d := fs.String("day", "", "day (YYYY-MM-DD)")
	return withApp("rollups", args[1:], fs, func(ctx context.Context, a *app.App) error {
		t, err := time.Parse("2006-01-02", *d)
		if err != nil {
			return err
		}
		return a.Store.RecomputeDay(ctx, t)
	})
}
