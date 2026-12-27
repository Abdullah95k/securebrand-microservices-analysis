# Evaluating models on Iraqi content (sb-eval)

No model is chosen without measurement. `sb-eval` runs any configured provider and model on a gold set, labelled by an Iraqi native speaker or, as the owner chose for the pilot, by the strongest model (Claude Opus 5.5, "silver" labels; section 2b). It uses the **same prompt, output schema and validation code as production**, and reports:
- **per-task accuracy:**
  - sentiment macro-F1 with 95% bootstrap intervals;
  - aspect sentiment (overall and on tracked brands);
  - entities and linking to the registry;
  - topics; intent, emotion, toxicity, spam, sarcasm, urgency; language and dialect;
  - ads (is it an ad, and which type) and possible legal or policy breaches (any, and by category);
- **measured cost** per 1,000 items from real token counts (Arabic tokenizes differently from English);
- **latency, refusals and errors.**

The gold set is real personal data. It lives in `/srv/securebrand/gold` on the pilot server (mode 700), never in git. `sb-eval sample` refuses to write inside a git checkout, `.gitignore` blocks `*.labels.jsonl`, and the repository holds only `testdata/analysis/synthetic-gold-example.jsonl` (invented texts).

Every command below runs **on the pilot server** (the DigitalOcean droplet), in the analysis's own checkout `~/securebrand-analysis`, from the image that `make analysis-image` builds (`sb-analysis:dev`). Go is not needed, and fbs's folder and containers are not touched.

## 1. Draw the gold set (once)

```bash
mkdir -p /srv/securebrand/gold && chown 65532:65532 /srv/securebrand/gold && chmod 700 /srv/securebrand/gold
```

```bash
make eval-sample
```

This writes `/srv/securebrand/gold/gold.labels.jsonl` with:
- **1,000 comments**, spread over pages and lengths, with brand mentions (25%) and Kurdish or Latin-script comments (10%) oversampled;
- **200 posts**, spread over pages and post types;
- **10% repeated copies** at the end, labelled again blind to measure consistency.

Items carry opaque ids, their text and their context (page name, post, parent comment). No author data is included, and **tagged people are written as `@user`**, exactly as production sends texts to the AI (`--keep-tags` keeps them, for a reason the owner approves). Change sizes with `make eval-sample EVAL_ARGS="--comments 1500 --posts 300"`.

**Images (optional, ~100):** the pilot downloads no media. To add images, put JPEG/PNG files in `/srv/securebrand/gold/images/` and add lines like this to the file:
```
{"id":"img-001","kind":"image","image_path":"/gold/images/001.jpg","post":"optional post text"}
```

## 2. Label

On the server:
```bash
make eval-label
```

On the labeller's computer, open a tunnel. The tool only listens on the server's own 127.0.0.1:
```bash
ssh -N -L 8099:127.0.0.1:8099 root@<server-ip>
```

Then open http://127.0.0.1:8099 in a browser. The page shows one item at a time; every **Save and next** writes the file. Stop with Ctrl+C and start again later: it continues at the first unlabelled item.
- **The guide for the labeller:** [labelling-guide.md](labelling-guide.md).
- **Giving the labeller access without full shell access:** create a user whose key allows only port forwarding (`restrict,port-forwarding,permitopen="127.0.0.1:8099"` in `authorized_keys`).

**Consistency,** once the repeated items at the end are done:
```bash
make eval-agreement
```

A sentiment kappa above 0.6 is good and above 0.8 very good. Lower means the guide needs clarifying before the labels are trusted.

## 2b. Labels from the strongest model instead (the owner's choice)

> **Not run for now (the owner, 7 November 2026: "just Haiku for now").** No Opus labels, not even once. Haiku is measured only if a person labels the sample (section 2), or once the owner allows this step.

Without a labeller, Claude Opus 5.5 (adaptive thinking, effort medium) labels the sample. Every other model is then measured by its agreement with Opus:

```bash
make eval-silver
```

- **Cost and time:** about $3-5 and 15-30 minutes for 1,200 items (4 requests at a time).
- **Labels:** each label records `labeller: model:claude-opus-5-5`.
- **What it measures:** agreement with Opus, not truth. It cannot show where Opus itself is wrong on Iraqi dialect (sarcasm, slang, local brands). A cheaper model scoring close to Opus is still a strong sign it is good enough. Production keeps checking the same way: the 0.02% audit sample is Opus too.
- **Unanswered items:** items Opus refused or missed stay unlabelled and are left out of the scores.

## 3. Run models

API keys go in `deploy/analysis/analysis.env` (see [the owner's steps](../owner/analysis-decisions.md)). Each run appends to `/srv/securebrand/gold/results.jsonl`:

```bash
make eval-run MODEL=claude-haiku-5-5
```

```bash
make eval-run MODEL=claude-sonnet-5-5
```

```bash
make eval-run MODEL=claude-opus-5-5 EVAL_ARGS="--thinking adaptive --effort medium"
```

```bash
make eval-run PROVIDER=gemini MODEL=gemini-3.1-flash-lite EVAL_ARGS="--effort low"
```

```bash
make eval-run PROVIDER=openai MODEL=gpt-5.4-nano EVAL_ARGS="--effort low"
```

Useful options (in `EVAL_ARGS`):
- `--group 10|25|40`: comments per request. Larger is cheaper; measure whether accuracy drops.
- `--thinking off|adaptive`, `--effort low|medium|high`: Haiku 5.5 thinks by default; off is the production default for comments.
- `--batch`: through the Batch API at half price. Results can take up to 24 hours, so let the command run, e.g. in `tmux`.
- `--limit 100`: a cheap first check.

**Run cost:** a full run of 1,200 items costs cents on Haiku and under ~$2 on Opus at list prices.

## 4. Report and choose

```bash
make eval-report
```

The report prints one row per configuration with every score (in %), its confidence interval, the measured cost per 1,000 items, tokens per item, latency, refusals and errors.

**How to choose, route by route:**
1. Find the best sentiment macro-F1 and its 95% interval.
2. Among the configurations whose sentiment score falls inside that interval and that pass the bar (proposed: macro-F1 ≥ 75, tracked aspect F1 ≥ 65, refusals < 1%), take the **cheapest**.
3. Check aspect F1 on tracked brands and linking: these matter most for brand monitoring.
4. Put the choice in `analysis.routes` and record the reason in the PR.

**Yearly cost with the measured tokens:**
```bash
make eval-cost MODEL=claude-haiku-5-5
```

It prints every mix, including `lean` (speech on a per-minute API) and `lean+whisper` (speech on an own server), and the cost by line. Send me the output together with the share of duplicate comments from `make pilot-stats`.

**Calibration:** fit the confidence map that drives escalation, and copy the output into `analysis.calibration_dir`:
```bash
docker run --rm -v /srv/securebrand/gold:/gold --entrypoint /usr/local/bin/sb-eval sb-analysis:dev calibrate --gold /gold/gold.labels.jsonl --model claude-haiku-5-5 /gold/results.jsonl
```

## Results (to be filled in after the runs)

| Route | Model | Sentiment F1 (CI) | Tracked aspect F1 | Topic F1 | USD / 1k items | Chosen |
|---|---|---|---|---|---|---|
| comment | | | | | | |
| post | | | | | | |
| image | | | | | | |

The recommendation, with the measured yearly cost at 100M / 300M / 1B items, goes in the design document (section 16) once these numbers exist.

## Our own models

These commands compare open models on our own servers with today's (the plan agreed on 22 December 2026). Each takes a server's address, so it also works for a server that no route uses yet: see "Model servers of our own" in [the runbook](../runbooks/analysis.md). Nothing here changes a route.

### What they are compared with (D-108)

The owner, 22 December 2026, asked whether two Iraqi Arabic speakers can label the sample: **"No, compare with Haiku"**. So Claude Haiku's answers are the yardstick for posts, comments and images. Every report must carry this sentence:

> Agreement with Haiku can't show that a model is better than Haiku, or where Haiku is wrong.

**Posts and comments:** against November's stored results, once that data is on the main server. No new paid call.
- Only results with the same prompt version are used together. The prompt changed to `p5` on 7 November, a few hours after the start in production.
- Each field is scored on its own. Rare fields that matter (threats, urgent, leaving for a competitor) get their own table with counts, because a model that never reports them can still score 99%.

**Haiku against itself** gives the ceiling: a model can't be expected to agree with Haiku more than Haiku does. November has less for this than expected:

| Second reading of the same item | In the database? |
|---|---|
| Same model, prompt and topic list | **No.** Storing such a result was treated as a repeat, and it was dropped |
| Same model and prompt, another topic list | Yes, when an item was analysed again. Fair for every field except topics |
| The same words under the same post and parent comment, sent in two requests | Yes: each was read by itself. Mostly short comments (contest answers, prayers), so the figure is too high for longer ones |
| An audit | Another model (Opus), so not Haiku against itself |
| An image | **No.** The same file isn't read twice, and a new result replaces the old one |

If those are too few, reading 1,000 comments and 300 posts a second time would cost under $1 (comments: $0.13 per 1,000, measured in November). **It is a paid call, so it waits for the owner's yes.**

**Images: a second model reads the same pictures** (built 22 December 2026, `analysis.media.compare`, off by default). Videos aren't compared.

1. The media worker analyses an image as always: the result is stored and published, and the file is acknowledged.
2. If the image is in the sample, the small copy that Haiku saw is still in the worker's memory. The second model gets that copy with the same question.
3. Its answer goes into a table of its own, `analysis.media_comparisons`, beside Haiku's. Nothing publishes it, and it changes no result.

- **No file is kept longer than today.** The copy in memory goes when the second model has answered, or after `timeout` (10 minutes by default, 30 at most).
- **At most 1,000 images,** every model together. To test two models, give the first `max_images: 500` and the second `1000`.
- **Never a paid service:** the settings are refused unless the provider is a server of our own (`http://`, no API key).
- **One picture at a time.** While the model is busy, other images are left out, so a slow model never holds up the analysis.
- **Left out:** profile pictures and banners, and images that the route's fallback model answered.
- **Kept as a failure of the model:** an answer that isn't the JSON asked for, one cut short, a refusal, and no answer in time. A server that can't be reached counts for nothing.

How to run it: "A second model on the same images" in [the runbook](../runbooks/analysis.md). The report (`sb-analysis media-compare report`) shows counts and scores only: the same sentiment, the words read, logos, names, topics, rare findings by count, and the time for an image.

**A server's address with `--url`:** the service `http://<release>-model-<name>:8000` inside the cluster, or a forwarded port. Input and output files with people's words are refused inside a git checkout.

### Posts, comments and images

`sb-eval run` as in section 3, with the server's address:

```bash
sb-eval run --gold gold.labels.jsonl --out own.jsonl --provider own --url http://127.0.0.1:8080/v1 --model <model> --effort "" --parallel 1 --resume
```

- **Accuracy needs no graphics card.** The same model at 4-bit in llama.cpp on a CPU gives the scores; only the speed must be measured on the card. A 4-bit GGUF file and the card's 4-bit file are made differently, so repeat about 50 items on the card before deciding.
- **It is slow on a CPU:** `--parallel 1`, and `--timeout` is 30 minutes for one request by default. Use `--group 1` or `--group 5`.
- **`--resume` goes on after a stop:** it leaves out the items already answered with the same settings. A failed request that is answered later isn't counted as an error.
- **On the shared server this is heavy work:** it needs the owner's yes, a limit on its processors, and a quiet hour.
- **Text in images** is measured in the same run ("OCR keyword recall"), from the gold file's `ocr_contains`.

### A comment classifier

A small classifier (CAMeLBERT, for example) gives a few labels for every comment. It is measured on the same gold set and in the same report as the AI models; labels it doesn't give show as "–".

```bash
sb-eval classify --gold gold.labels.jsonl --out own.jsonl --url http://127.0.0.1:8000 --model <name>
```

The server answers `POST /v1/classify` with one item per text, in order:

```json
{"items": [{"sentiment": {"label": "negative", "score": 0.93}, "sarcasm": {"label": "no", "score": 0.98}}]}
```

The labels are `sentiment`, `intent`, `emotion`, `toxicity`, `lang`, `dialect` (the analysis's own values) and `sarcasm`, `spam`, `urgent` (`yes` or `no`). Any other value is an error. A language model such as GlotLID is measured the same way, with `lang` only and its Arabic labels folded to `ar`. No such server exists yet. It reads each comment alone, while the AI models also see the post and the parent comment.

### Embeddings

```bash
sb-eval retrieval --pairs pairs.jsonl --out scores.jsonl --url http://127.0.0.1:8080 --model <model>
```

- **The pairs file** has one pair a line: `{"id":"1","a":"<text>","b":"<text>","same":"story"}`. `same` is `story` (the same event or announcement), `topic` (the same subject only) or `different`. Hard pairs decide the test: the same company in two different stories, or one story in dialect and in formal Arabic.
- **What it reports:**
  - **Same story AUC:** the chance that a same-story pair is closer than another pair. 50% is guessing.
  - **Grouping F1:** how well one threshold groups the pairs. The threshold is chosen on one half and scored on the other.
  - **Search:** how often the right text comes first, or in the first 10. With few pairs this is easy for every model.
  - **Speed:** texts a second on that server.
- **`--api openai`** is for servers with OpenAI's API (`--url .../v1`), with `--dims 1024` for the length. A hosted API is a paid call, so it needs the owner's yes; its key goes in `SB_EVAL_EMBED_API_KEY`.
- **`--query-prefix`:** Qwen3-Embedding and Harrier want an instruction before the question, not before the texts searched: `--query-prefix $'Instruct: Find posts about the same story\nQuery: '`. Measure such a model with and without it, under two names (`--name`).

**Decided on 27 December 2026 (the owner's D-156):** Qwen3-Embedding-8B at DeepInfra, confirmed that evening by the check with our own texts; before it (D-154) it was to be BGE-M3 on our own server. The figures on Belebele, the check (`sb-analysis vectors check`) and what decided are in [`text-vectors.md`](../design/text-vectors.md).

**The pairs without people** (the proposal of before; step 1 was run on 27 December, the others weren't):

| Step | Pairs | What it shows | Our own models | OpenAI |
|---|---|---|---|---|
| 1 | [Belebele](https://huggingface.co/datasets/facebook/belebele) (CC-BY-SA-4.0): the same 488 passages, translated by people into Iraqi (`acm_Arab`) and formal Arabic | whether an Iraqi text finds the formal text on the same story | $0 | about $0.03 a run of both sets |
| 2 | [STS22](https://huggingface.co/datasets/mteb/sts22-crosslingual-sts), Arabic part: pairs of news articles, scored by people for how alike they are. Its licence isn't stated: a legal point to check first | same story or not | $0 | under $0.10 |
| 3 | About 1,000 pairs of our own posts, chosen from what each model finds close, judged by Haiku | our own kind of text | $0 | about $0.10, and about $0.10 for Haiku |

The prices are estimates from list prices and text lengths. Steps 1 and 2 have human judgments, but aren't social media, and the models may have seen them in training. Step 3 has our text, but only Haiku's opinion. I'd run step 1 for our own models first: it is free and needs no data of ours.

**Step 1's two sets** come from `scripts/analysis/belebele-pairs.py`, always the same:

```bash
python3 scripts/analysis/belebele-pairs.py <folder with the two files> halves > halves.jsonl
```

```bash
python3 scripts/analysis/belebele-pairs.py <folder with the two files> questions > questions.jsonl
```

| Set | Right pairs | Letter matching finds the right text first |
|---|---|---|
| `halves`: the first half in Iraqi, the second half in formal Arabic | 486 | 47% |
| `questions`: an Iraqi question, the formal passage that answers it | 900 | 69% |

- **The measure that decides:** how often the right text comes first (`sb-eval retrieval`, "Search"), on `halves` first, because grouping posts on one story is our main use. Then same-story AUC.
- **A model that doesn't beat letter matching clearly isn't worth a server.**
- Whole passages against whole passages are left out: every article appears once, so that would be too easy to tell models apart.

**Step 1's results for our own models** (run by the master session, 22 December 2026; no paid call, no data of ours):

| Model | `halves`: right text first | `questions`: right text first | `halves`: same-story AUC (95%) | Texts a second, 4 CPU cores |
|---|---|---|---|---|
| **Harrier 0.6B** | **74.5%** | 78.0% | **89.2** (87.2 to 91.0) | 3.6 |
| Harrier 0.6B with an instruction | 70.6% | 77.6% | the same | |
| BGE-M3 | 69.5% | **81.6%** | 86.2 (83.8 to 88.3) | **5.9** |
| Qwen3 0.6B | 63.4% | 74.3% | 85.4 (82.8 to 87.7) | 3.8 |
| Qwen3 0.6B with an instruction | 64.8% | 77.3% | the same | |
| Letter matching | 47% | 69% | | |

The same questions compared one by one, without an instruction (paired, 20,000 draws). No range includes zero, so every difference is more than chance:

| Set | Better | Than | Points (95%) |
|---|---|---|---|
| `halves` | Harrier | BGE-M3 | 4.9 (1.2 to 8.6) |
| `halves` | Harrier | Qwen3 | 11.1 (7.0 to 15.0) |
| `halves` | BGE-M3 | Qwen3 | 6.2 (2.7 to 9.7) |
| `questions` | BGE-M3 | Harrier | 3.6 (1.1 to 6.1) |
| `questions` | Harrier | Qwen3 | 3.7 (1.1 to 6.2) |
| `questions` | BGE-M3 | Qwen3 | 7.2 (4.7 to 9.8) |

- **By the rule above, Harrier 0.6B comes first.** BGE-M3 is close behind, better at search and about 1.6 times as fast. Qwen3 is out.
- **All three beat letter matching** by at least 16 points on `halves`; on `questions` Qwen3 beats it by 5 only.
- **An instruction before the question** makes Harrier worse at grouping, and Qwen3 slightly better. Harrier goes without one.
- **Not known yet:** how OpenAI's model, today's choice (D-094), does on the same two sets. That is about $0.03 and waits for the owner's yes, so nothing changes until then.
- **What these figures can't say:** the texts are encyclopedia-like passages that people translated, not posts, and the models may have seen them in training.
- **How it was run:** 32-bit numbers on CPU. The vector is the last token's for Harrier and Qwen3, and the first token's for BGE-M3.

## Speech-to-text (videos)

Iraqi-dialect transcription quality is unknown, so it is measured before choosing.

**Compared, all on our own servers** (no audio leaves them: decision 20):

| Server | Setting |
|---|---|
| Whisper large-v3-turbo as it runs today | voice detection on, conditioning on previous text on |
| The same Whisper, batched | `WHISPER__USE_BATCHED_MODE=true`: voice detection on, conditioning off |
| Cohere Transcribe 2.0, and its nano version | vLLM needs the `-vllm` repository of the model |
| Jais-ASR | |
| A Whisper turbo fine-tuned on Arabic dialects (`oddadmix/whisper-large-v3-turbo-arabic-dialectal-v2`) | to be converted to CTranslate2 first |

Today's server (Speaches 0.8.3) turns voice detection on by itself. It has no request setting for conditioning on previous text, which can make Whisper repeat itself; only its batched mode turns that off (read in the source of Speaches 0.8.3 and faster-whisper 1.1.1).

**Kurdish:** Whisper has no Kurdish, neither Sorani nor Kurmanji (its language list in faster-whisper's source), and neither has Cohere Transcribe 2.0 (its card lists 14 languages). Production tells Whisper that every video is Arabic, so a Kurdish video without captions gets Arabic-looking text, stored as `ar`. That text is likely wrong. Since 22 December a metric counts such videos, as far as the post's text or the account's latest posts show it, and `analysis.media.video.skip_kurdish` (off) leaves their transcript empty (runbook, "Kurdish videos"). Kurdish work is postponed (D-104).

**The test** (D-108: public sound with human transcripts, since nobody types ours):
1. **Clips:** the Iraqi part of [GigaSpeechBench](https://huggingface.co/datasets/speechcolab/GigaSpeechBench) (`Low-Resource-Languages/data/IRQ`; about 20 hours of YouTube, typed by professionals, CC-BY-4.0). A random sample of 30 to 60 minutes across its recordings, only segments marked valid, the same for every server. Clips with loud music were left out of the set, so real videos will be harder.
2. **Where:** in a development container, on a processor, one server at a time. Nothing touches production. The speeds are only comparable with each other.
3. **The clips file,** outside git, one line a clip: `{"id":"1","audio":"1.wav","text":"<what is said>","names":["<brand, person or place said>"],"group":"<recording>","seconds":12}`. `text` is empty for a clip without speech. `names` can be left out.

**The master session runs it** (22 December), on 120 clips from all 102 recordings: 40 minutes, 5,180 words. Jais-ASR isn't in it: its runtime would have to be built from a changed copy of an outside project.
- **Production fixes the temperature at 0,** so Whisper never tries a repeated text again. The test must do the same.
- **Clips under 30 seconds can't show the difference between today's setting and the batched one:** Whisper works in windows of 30 seconds, and the text before only matters from the second one.

**The result on short clips** (the master, 22 December; public Iraqi YouTube sound, not our own videos):

| Server | Word errors % (95% interval) | Capped % | Character errors % | Looped clips | Speed (× real time, 4 CPU cores) |
|---|---|---|---|---|---|
| Cohere Transcribe 2.0 | 28.2 (25.0–31.4) | 28.0 | 12.5 | 1 | 4.3 |
| Cohere 2.0 nano | 33.3 (27.7–41.4) | 30.8 | 14.9 | 2 | 8.3 |
| Whisper turbo tuned on Arabic dialects, batched | 37.8 (33.9–41.8) | 37.4 | 16.9 | 2 | 2.3 |
| Whisper turbo, batched | 46.0 (41.2–50.9) | 45.8 | 23.8 | 3 | 2.5 |
| Whisper turbo, as in production | 46.5 (41.4–52.2) | 45.3 | 22.5 | 4 | 2.4 |

- **Cohere 2.0 is better than each of the others, clip by clip:** by 18.3 points than today's Whisper (14.7 to 23.2), 9.7 than the tuned one (7.7 to 11.6) and 5.1 than nano (1.5 to 11.4).
- **The tuned Whisper is 8.7 points better than today's** (5.6 to 12.9).
- **Not settled:** nano against the tuned Whisper (4.5, −1.4 to 8.2), and Whisper's two modes (0.5, −2.4 to 4.4).
- **Limits:** the typed text of at least two clips is probably incomplete, which counts the same for all. Speeds are rough, because other work ran beside them. The set has no clip without speech.

**The result on longer clips** (this repository's session, 22 December): 60 stretches of the same set, 45 to 60 seconds each (48 minutes, about 6,200 words), and 6 clips without speech. Temperature 0 for all.

| Server | Word errors % (95% interval) | Character errors % | Looped clips | Invented text on 6 clips without speech | Speed (× real time, 3 CPU cores) |
|---|---|---|---|---|---|
| Cohere Transcribe 2.0 | 29.2 (25.8–33.0) | 12.9 | 1 | 0 | 3.9 |
| Cohere 2.0 nano | 32.1 (28.4–36.3) | 14.1 | 0 | 0 | 5.2 |
| Whisper turbo, as in production | 48.2 (42.8–54.4) | 26.8 | 7 | 1 | 2.1 |
| Whisper turbo, batched | 49.5 (43.9–55.6) | 28.2 | 9 | 1 | 2.6 |

- **The order is the same as on short clips,** and the errors are about the same for each server.
- **Cohere 2.0 is better than today's Whisper by 19.0 points** clip by clip (15.5 to 23.0), and than nano by 2.9 (1.9 to 4.1). Nano is better than today's Whisper by 16.1 (13.0 to 19.5).
- **Batched mode doesn't help Whisper on longer clips either** (1.4 points worse, −0.9 to 3.6: not a real difference). It is somewhat faster.
- **Loops:** neither Whisper mode is free of them. The first count (4 and 5) missed those that repeat one letter, 146 to 444 times, because the scoring folds repeated letters; the report counts them since 22 December. The word errors don't change. The loop guard (`analysis.media.video.stt_max_repeats`) shortens 5 of today's Whisper's texts and 7 of the batched ones, none of Cohere's, and leaves every score about the same: it removes noise, it doesn't make a model hear better. Six clips without speech are too few to say how often each invents text.
- **Limits:** the first three ran while other work used the processor, so the speeds are rough. The tuned Whisper wasn't in this run. Names weren't scored, because the set doesn't mark them. Our own videos, with music and bad sound, will be harder for every server.

**So far nothing speaks against Cohere 2.0** as the replacement for Whisper. Its licence, and nano's, is Apache 2.0 (their model cards). Before a switch: its speed and memory on the real server, and a look at our own videos' transcripts by someone who understands Iraqi. **Nothing is switched: that is the owner's decision.**

### The converted models

The figures above come from the published models run with their own code. In production llama.cpp would run converted copies. Tested on 22 December (with the owner's permission; public clips only, in a development container): llama.cpp `server-b13597`, the same 60 longer clips, cut into pieces of at most 35 seconds as Cohere's own code does, temperature 0, 4 CPU cores.

| Model, 8-bit files | Word errors % (95% interval) | Difference from the published model, in points | Speed (× real time) | Peak memory |
|---|---|---|---|---|
| Cohere Transcribe 2.0 | 29.1 (25.7–32.8) | 0.1 better (−0.1 to 0.3): none | 1.7 | 3.2 GB |
| Cohere 2.0 nano | 32.0 (28.2–36.1) | 0.1 better (−0.2 to 0.5): none | 4.9 | 1.2 GB |

- **Sound over about 35 seconds is refused** (HTTP 400): 34 seconds passed, 36 didn't. Cut into 19 pieces, a ten-minute recording comes back whole from both (large 6 minutes, nano 2).
- **The temperature has to be set.** Without it llama.cpp uses 0.8: the same clip gives different texts, and nano makes 1.5 points more word errors (0.6 to 2.5). The chart sets it to 0.
- **The 8-bit files lose nothing measurable** and are about 1.4 times as fast as the BF16 ones, with less memory.
- **Complete silence:** nano wrote 3,467 words for 30 seconds of it, the large model none. Cohere's own code adds a trace of noise to the sound, which llama.cpp leaves out. With noise of one step in 32,768 nano writes nothing either.
- **The language** can be left open (0.4 points more errors with nano, −0.1 to 1.3: not a real difference). It stays set to Arabic.

**The way proposed for our worker:** pieces of at most 34 seconds, cut in the middle of the longest pause of their last 10; pieces with nothing louder than −55 dBFS aren't sent; noise of one step in 32,768 added; at most 600 tokens of text a piece.

| Model, 8-bit files | Clips | Word errors % (95% interval) | Against the published model, in points | Against Cohere's own cut |
|---|---|---|---|---|
| Cohere 2.0 nano | 60 | 31.9 (28.2–36.3) | 0.1 better (−0.4 to 0.7): none | 0.0 (−0.5 to 0.6) |
| Cohere Transcribe 2.0 | the first 20 | 27.6 (21.8–33.1) | 0.5 better (−0.5 to 1.3): none | 0.4 better (−0.4 to 1.3) |

- **Whether a cut costs words at all isn't known:** there is no uncut run to compare with. Both ways of cutting give the same errors.
- **Music and noise:** 40 stretches of the same recordings, 13 minutes, where neither the annotators nor a speech detector (Silero) found speech. Nano wrote 57 words on 4 of them, the large model 48 on 3. Nearly all are on two stretches where both wrote text; on the longer one 22 of about 36 words are the same in the same order, so somebody probably speaks or sings there (nobody has listened). The rest is 7 words and 1. No speech detector is needed so far; the set has little loud music, though, and TikTok has more.
- **Speed:** nano 5.8 × real time and the large model 1.8, with nothing else running. The published model's own code was more than twice as fast as llama.cpp for the large one. By that, a normal day of TikTok videos would need very roughly 12 to 25 cores with the large model, 4 to 8 with nano and 8 to 19 with today's Whisper.

**Built on 22 December,** off by default (`analysis.media.video.stt_split_seconds`, package `internal/speech`): its cuts are the same as in this test, sample by sample, in all 67 sound files. `sb-eval speech --split 34` sends clips the same way. Nano is proposed as the first one to switch to, because of the cores; the owner decides.
- **Measured with the worker's own code** (nano, all 106 clips and stretches): 31.9% word errors (28.2 to 36.1), as in the test (0.0 points apart, −0.2 to 0.3). No text on the 6 clips without speech, and 59 words on 4 of the 40 stretches without speech (57 in the test). None of the 165 pieces reached the text limit, and none failed.

**The last check before the switch** compares both on 30 of our own videos, on the real server: "The check before the switch" in [the runbook](../runbooks/analysis.md). It wants 8 with music or noise behind the speech, so that had to be told from the sound:
- **The measure:** speech falls quiet between words, and something behind it fills those pauses. A video counts as loud when its quiet moments (10th percentile of 20 ms levels) are less than 20 dB under its loud ones (95th).
- **Tried on 91 to 98 stretches of 45 seconds** from the public recordings, with their own music and noise mixed under the speech: it finds 80% of them at 5 dB under the voice, 68% at 10 dB, 34% at 15 dB. Without anything mixed in it says loud for 4 to 5%, and some of those may really be. Stretches of 8 to 30 seconds give much the same.
- **It can't tell music from a crowd or traffic.** That would need another model.

```bash
sb-eval speech --clips clips.jsonl --out transcripts.jsonl --url http://127.0.0.1:8000/v1 --model <model> --system <name in the report>
```

```bash
sb-eval speech-report --clips clips.jsonl transcripts.jsonl
```

**The report:**
- **Word errors,** with a 95% interval: wrong, missing and added words over the words said. Letters and marks that people write differently (hamza, taa marbuta, vowel marks, digits) aren't errors. Dialect has no fixed spelling, so **character errors** are shown too.
- **Capped word errors:** the same, with at most every word of a clip wrong, so one repeating clip doesn't decide the comparison.
- **Names written:** the share of the names said that came through. They matter most to us.
- **Looped clips** (a phrase, or one letter, over and over where the speaker doesn't repeat it), and **text written on clips without speech.**
- **Speed,** in seconds of sound per second.
- **The same clips, two servers at a time:** how many points apart they are, with a 95% interval. A difference is real when the interval leaves out zero. The servers' own intervals can overlap all the same, because some clips are hard for every server.

With about 4,000 spoken words, a gap of under roughly 5 points between two servers doesn't decide anything (estimate).

### Our own 30 videos

The check before the switch ([runbook](../runbooks/analysis.md#changing-the-speech-model)), read by the owner on 27 December 2026 without knowing which text is whose:

| Videos | The small Cohere model better | Whisper better | Equal | Both useless |
|---|---|---|---|---|
| All 30 | 7 | 2 | 5 | 16 |
| 19 with music or noise behind the speech | 3 | 2 | 2 | 12 |
| 9 longer than a minute | 3 | 1 | 1 | 4 |

- **It doesn't decide by itself:** of the 9 that one model won, 8 would have to go to the same one.
- **The owner switched to the Cohere model** that evening, with the public clips (31.9 % of the words wrong against Whisper's 48.2 %) and half the time a minute.
- **Many of the 16 are songs or chants,** the owner says; which ones isn't noted. No sound is kept, so these 30 can't be used to test a way to recognise them.
- **A candidate for that: YAMNet** (Google, Apache 2.0, 3.7 million weights). It judges about every second of sound by 521 classes, among them Speech, Singing, Chant, Choir, Child singing, Rapping and, separately, Music. Its page gives no accuracy for each class, and it has none for latmiyat or Quran recitation. Not tried yet.
