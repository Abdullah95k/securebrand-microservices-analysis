# Vectors for every text

*Design, 27 December 2026. Built: the job that makes the vectors (role `vectors`, off by default, on in production since 27 December, 23:36; [runbook](../runbooks/analysis.md#vectors-for-every-text)), and before it our own vector server and the checks that chose the model. The platform builds the tables and the writer.*

**Asked by the owner** (27 Dec): vectors for everything: posts, comments, and the text the AI makes from images and videos.

**The model:** Qwen3-Embedding-8B at DeepInfra, an outside service (the owner's D-156, 27 Dec, in place of our own BGE-M3, D-154). The check with our own texts confirmed it that evening: better than BGE-M3 in all three sets ([figures](#the-model-chosen-with-our-own-texts)). So the texts leave our servers, without account names and without IDs; a text itself can name people. If DeepInfra ever drops out, the best of our own is Arctic L v2, and all vectors are made again: two models' vectors can't be compared.

**Today** (`analysis.embed`): only posts and comments the AI has read get one, from their own text, 1,024 values, one text at a time at the full price, kept in PostgreSQL (5.7 KB each with the index). Comments not read, and the text from pictures and videos, get none. Nothing reads the vectors yet.

## How it works

1. **ClickHouse is the source, not our database.** The job asks it for texts without a vector, has them made, and publishes the vectors. So old and new texts, posts, comments and pictures go the same way; live reading isn't touched; and a deletion here never waits for a vector.
2. **The same text once.** `comments`, `posts` and the picture and video results have a column with the text's hash, made by ClickHouse itself. A vector belongs to hash, piece, length and model, not to an item. An edited text has another hash, so it gets its own vector by itself.
3. **One text, one vector; nothing is joined together.** The description, the text in the image and the transcript each get their own. The text in a news picture is the post's real message; the description is one English sentence, so mixed together they would be neither.
4. **Long texts in pieces** of at most 1,500 letters, cut at a sentence's end. Mostly transcripts: one vector for an hour of talk says little.
5. **No vector** for a text with fewer than two letters once links and @names are taken out: a comment that only tags a friend says nothing.
6. **New texts first,** of every kind, by the time ClickHouse wrote them (every 10 minutes). Then the older ones, the newest month first: posts, the text in pictures, descriptions, transcripts, comments. Older ones may use 85 % of a day's money, so new ones always have some left.
7. **Side by side.** DeepInfra's answers take from half a second to about 30 seconds. So 64 requests of up to 128 texts run at once, and up to four pages of 50,000 texts are under way beside the oldest one: a slow answer holds up no other. Each has a connection of its own, because one that all share can hang and stop everything (27 December, 15 minutes). A request that fails or takes more than a minute is tried again up to four times. A text the model refuses is left out alone, not with its neighbours.
8. **PostgreSQL keeps nothing of it but how far the job is and what a day has cost** (migration 00079). A vector is published as soon as it is made; after a crash the last pages are looked up again in ClickHouse, and what isn't there yet is made again, with the same key. The vectors in `analysis.embeddings` are another model's: they are made again, not moved.
9. **It stops at the day's limit in dollars** (`daily_usd`, its own, beside the AI's budget) and goes on the next day. What a request may cost is set aside before it is sent.

**Measured** (27 December, this session's container, made-up texts, a stand-in for the model that answers in 2 to 6 seconds and one time in 50 in 25): about 1,800 texts a second, with about 120 MB of memory. How fast DeepInfra itself answers so many decides on the real server. **There** (28 December, 00:50): 2.1 million posts in about 9 minutes, about 3,900 a second.

## Our own server (built, not used)

- **What it is:** BGE-M3 (BAAI, MIT licence) with its weights in 8 bits, ONNX Runtime on CPU, in an image of its own (`deploy/docker/Dockerfile --target analysis-embed`). The 8-bit file is made in the image's build from the ONNX file BAAI publishes (`deploy/embed/convert.py`) and compared by its SHA-256. It is 570 MB, so nothing is downloaded at a start.
- **Asked** as text-embeddings-inference is (`POST /embed`), so `internal/embed`'s client works with either.
- **Side by side:** a request's texts go through the model in groups of about the same length (up to 256 tokens a group), as many groups at once as there are threads, one thread each. Measured on 27 December with 4 threads in this session's container:

  | How | 64 letters, a second | 283 letters, a second |
  |---|---|---|
  | as in the check: one group with 4 threads, 64 texts a request | 52 | 16 |
  | the same, 512 texts a request | 71 | 18 |
  | 2 groups with 2 threads each, smaller groups, 512 texts | 106 | 25 |
  | **4 groups with 1 thread each, sorted by length** | **140** | **34** |

  The vectors are as good: `halves` 68.1 and `questions` 80.9 at 1,024 values, 63.8 and 77.1 at 512 (before: 68.5, 80.4, 64.0, 77.8).
- **In bytes:** asked with `"encoding_format": "base64"`, it answers with 32-bit numbers in base64, not with a list of digits. Rounding to 8 bits stays with the caller, because a comment's vector is cut first.
- **Needs** 1.2 to 1.4 GB of memory with our texts and pieces. With nothing but the longest texts it takes (1,024 tokens, about 3,200 Arabic letters; longer ones are cut): 1.8 GB with 4 threads, 2.3 GB with 8. Little CPU is requested, so that collecting goes first when the machine is busy.
- **Nothing goes out:** the library that runs the model (onnxruntime 1.32) sends usage events to Microsoft unless it is told not to. The server and its image tell it (`ORT_DISABLE_TELEMETRY=1`). Checked on 27 Dec: three tries to connect without it, none with it, and the same vectors.
- **Speed on our server:** in the check, before the change above, 45 a second (70 letters) and 10 a second (408 letters), with 4 threads. If the change brings there what it brought here, that becomes about 120 and 20: calculated, to be measured (`vectorsCheck.speedOnly`, [runbook](../runbooks/analysis.md)).
- **What that would mean,** with 4 threads (calculated):

  | | Before | With about 120 a second |
  |---|---|---|
  | The busiest day so far: 3.5 million new comment texts | 22 hours | about 8 hours |
  | 20 million old comment texts, once | about 5 days | about 2 days |
  | 2 million old posts, once | about 2.6 days | about 1.3 days |

  8 threads would make it faster, but not twice as fast if the machine has no 8 cores free.
- **A text's vector isn't quite the same every time:** the 8-bit ranges are taken over the texts that run together, so one text alone and among others is 0.98 alike (middle value; the least of 512 was 0.95). The figures below include that.

## Another model

The server takes one by its settings (`deploy/embed/server.py`): files, how a text's vector comes out of the model, the words some models want in front of a stored text and of a search, and the length. The check compares several of our own servers on the same texts, without the paid side ([runbook](../runbooks/analysis.md), "Other models").

**How the 8-bit file is packed decides the speed.** EmbeddingGemma 2 (Google, Apache 2.0, 270 million weights for text) with 4 threads in this session's container, 27 December, one run each:

| File | 61 letters, a second | 241 letters, a second |
|---|---|---|
| the ready-made 8-bit one (onnx-community): weights in 8 bits, calculated in 32 | 23 | 8 |
| the same, told to calculate in 8 (`accuracy_level` 4) | 43 | 11 |
| **its full file, packed with our `convert.py`** | **148** | **42** |

So a model is timed with a file from `convert.py`, not with a ready-made one. The container's own speed varies by a third between runs, so models are compared in turns, five rounds, middle values (27 December, 18:53, 4 threads):

| Model | 61 letters, a second | 241 letters, a second | Memory |
|---|---|---|---|
| BGE-M3 | 186 | 53 | 1.2 GB |
| **Harrier 270M** (Microsoft, MIT, 640 values) | **355** | **93** | 0.8 GB |
| EmbeddingGemma 2 | 153 | 47 | 0.9 GB |
| Arctic L v2 (Snowflake, Apache 2.0), its ready-made 8-bit file | 125 | 37 | 1.2 GB |

Arctic is built like BGE-M3, so packed by us it should be as fast as that; not measured yet.

**How well it finds** (public sets, 8-bit values, both files from `convert.py`; right text first, `halves` / `questions`):

| Values | BGE-M3 | EmbeddingGemma 2, as a search | EmbeddingGemma 2, text against text | Arctic L v2, as a search | Harrier 270M, as a search |
|---|---|---|---|---|---|
| 1,024 | 68.1 / 80.9 | (it has 768) | | 71.0 / 80.2 | (it has 640) |
| 768 | 65.8 / 79.4 | 69.1 / 80.3 | 64.2 / 78.8 | 71.0 / 80.4 | |
| 640 | | | | | 70.4 / 77.7 (the platform) |
| 512 | 63.8 / 77.1 | 67.7 / 79.8 | 63.6 / 78.4 | 71.0 / 79.2 | 70.6 / 77.7 |
| 256 | 58.4 / 71.3 | 66.0 / 77.6 | 61.9 / 74.2 | **71.6 / 78.4** | 60.3 / 65.6 |

At full length all are about equal. Shortened, Arctic loses nothing down to 256 values, EmbeddingGemma 2 a little; Harrier holds to 512. Text against text both new ones lose, up to 7 points for questions. (Arctic's figures are from its ready-made file.) The sets are small (486 and 900 questions), so a difference under about 4 points isn't proven. Our own texts decide.

## Contract event (`analysis.text_vectors.v1`, contracts v1.20.0)

One record for each vector. Key: `text_hash` in hex, `piece`, `dims`, `model`, with colons between them. The topic keeps three days and isn't compacted.

| Field | What |
|---|---|
| `text_hash` | 16 bytes, as ClickHouse gave it (`sipHash128(text)`, a column of its own on `posts`, `comments` and the picture and video results). We send it back unchanged and never compute it, so both sides can't differ. |
| `piece`, `pieces` | 1 and 1 for a whole text; for a long one, which piece and of how many. |
| `char_start`, `char_end` | a piece's place in the text, in Unicode characters; both 0 for a whole text. |
| `model` | `qwen3-embedding-8b`. |
| `dims` | how many values: 1,024 (posts, pictures, videos) or 512 (comments). |
| `vector` | `dims` bytes: each value in 8 bits, by the vector's own largest. Cosine similarity needs no scale. |
| `made_at` | when it was made. |

No text, no item ID, no account.

**Two tables in ClickHouse,** `text_vectors_1024` and `text_vectors_512`, both ordered by `text_hash, piece`. A text that is both a post and a comment gets one vector in each; the job looks for what is missing in each table by itself. Their index has a mark every 256 rows, not 8,192: looking up 1,000 hashes among 20 million rows then reads 2.3 million rows, not 14 million (measured here on 27 December).

**A limit of ClickHouse 26.8** (tried on 27 December): its vector index takes 32-bit, 64-bit or BFloat16 values only, not 8-bit ones. Without an index, comparing one vector of 512 values with 300,000 others takes 0.3 seconds with 2 threads, so about 20 seconds with 20 million. That is enough for reports and groups. If a page of the portal ever has to search all comments at once, a BFloat16 column with an index can be derived from the same vectors (twice the bytes, and the index wants memory).

**Erasure:** when a person's texts are deleted in ClickHouse, the writer also deletes their vectors, unless another item has the same text (the platform). The job reads its texts from ClickHouse, not from Kafka, so it doesn't make them again. Two small gaps: a text the job had read just before the erasure is published seconds to minutes later; and a writer that starts again at an older place of the topic writes up to three days of vectors again. Such a vector has no text and no ID beside it, only a hash that belongs to nothing any more.

## Size and price

About 22.5 million different texts once, and about 3.6 million a day (5 million new comments a day, 71 % of them different).

| Values, 8 bits each | Bytes each | Once | A day | A year |
|---|---|---|---|---|
| 1,024 | 1,024 | 23 GB | 3.7 GB | 1.3 TB |
| 512 | 512 | 12 GB | 1.8 GB | 0.7 TB |
| 256 | 256 | 6 GB | 0.9 GB | 0.3 TB |

16 bits a value take twice that and find nothing more (below).

- **Length:** 1,024 values for posts and for the text from pictures and videos, 512 for comments (the platform's decision, confirmed by the check). A vector of 1,024 cut to its first 512 can be compared with a comment's. That is about 13 GB once and 0.7 TB a year, as nearly all texts are comments.
- **Price:** $0.01 a million tokens: about $10 once for everything older (1,005 million tokens) and about $1 on a busy day (109 million), calculated.

## The test before anything big

Two models' vectors can't be compared, so a later change means making all of them again.

**The public sets** (Belebele, 27 December; how often the right text comes first, in %):

| Model | Values | `halves` | `questions` | short questions |
|---|---|---|---|---|
| OpenAI `text-embedding-3-large` | 1,024 | 76.5 | 77.4 | 96.1 |
| BGE-M3, 32-bit weights | 1,024 | 69.5 | 81.6 | 96.5 |
| | 512 | 65.0 | 78.9 | 96.0 |
| **BGE-M3, 8-bit weights** (a published file) | 1,024 | 68.5 | 80.2 | 96.1 |
| | 512 | 63.8 | 77.4 | 96.0 |
| **BGE-M3, 8-bit weights, our own file** | 1,024 | 68.5 | 80.4 to 80.6 | |
| | 512 | 63.8 to 64.0 | 76.7 to 77.8 | |
| Harrier 0.6B | 1,024 | 74.3 | 77.9 | 94.7 |
| | 512 | 67.3 | 68.4 | 92.1 |

- The platform measured all but our own file, which was measured here, twice. Our rows are with 8 bits a value; the platform's are partly with 32, which makes at most half a point.
- **OpenAI against BGE-M3 in 8 bits,** search by search: 8.0 points more on `halves` (3.9 to 12.1), 2.8 fewer on `questions` (0.1 to 5.4), none on the short ones (1.6 either way).
- Harrier loses much more when it is cut, and is slower.

### The model, chosen with our own texts

The same check as [below](#the-checks-result), 27 December, 8 bits a value; how often the right one comes first, and in the first 10, in %. The last column: points fewer than Qwen's.

**Qwen3-Embedding-8B at DeepInfra** (20:36, $0.012 paid), with an instruction before searches. Every difference is real (95 %):

| Set | Values | Qwen3-Embedding-8B | BGE-M3 in 8 bits | BGE-M3 |
|---|---|---|---|---|
| A picture's text, its post | 1,024 | **61.9 / 78.0** | 58.9 / 74.5 | −3.1 |
| | 512 | 60.4 / 76.9 | 58.1 / 72.3 | −2.3 |
| | 256 | 59.8 / 75.6 | 57.3 / 71.5 | −2.5 |
| A comment, its post | 1,024 | **10.0 / 22.7** | 7.1 / 15.9 | −2.9 |
| | 512 | 8.6 / 21.4 | 6.1 / 14.2 | −2.5 |
| | 256 | 8.0 / 19.1 | 5.6 / 14.4 | −2.4 |
| First half of a post, its second | 1,024 | **56.9 / 79.6** | 54.0 / 79.3 | −2.9 |
| | 512 | 57.0 / 79.0 | 53.5 / 78.2 | −3.5 |
| | 256 | 54.9 / 78.3 | 50.4 / 74.2 | −4.5 |

- 0 requests refused, 0 failed. With 32 side by side an answer took 2.7 to 15.7 seconds in the middle, by kind of text, and at most 24.1: the job is built for that.
- Whether searches keep the instruction: [below](#the-wording-of-a-search). It doesn't change the stored vectors.

**Our own models** (19:58, no cost), the first in %, at full length / 512 / 256 values:

| Model | A picture's text | A comment | Halves |
|---|---|---|---|
| BGE-M3 | 58.1 / 57.9 / 56.7 | 7.2 / 6.0 / 6.3 | 55.3 / 53.6 / 50.6 |
| Arctic L v2 | 60.5 / 59.3 / 59.2 | 8.0 / 7.8 / 7.3 | 53.8 / 53.9 / 53.8 |
| Harrier 270M | 57.8 / 57.5 / 53.1 | 7.1 / 6.9 / 5.3 | 55.8 / 54.7 / 50.7 |
| EmbeddingGemma 2 | 59.7 / 59.7 / 58.0 | 8.7 / 8.1 / 7.3 | 53.1 / 52.7 / 51.1 |

- Arctic with 256 values finds about as well as BGE-M3 with 1,024: the one to take if DeepInfra ever drops out. Harrier is about twice as fast.

### The wording of a search

**A search that somebody types gets the instruction in front, a stored text never does:**

```
Instruct: Given a web search query, retrieve relevant passages that answer the query
Query:<what was typed>
```

- **Two lines, in English, whatever language the search is in,** as the model's page has it.
- **1,024 values are asked for once.** They search posts, pictures and videos as they are. For comments the first 512 are taken, and nothing else is needed: cosine similarity has no scale.
- **"More like this" and groups** compare the stored vectors with each other. Nothing is asked, so nothing gets an instruction.
- **What is typed goes to DeepInfra,** and it can name a person. A name is better found by its letters than by its meaning.
- **It can be changed any day** without making a stored vector again, so it belongs in a setting, not in the code.

**Our own texts, with and without** (27 December 20:36, and 28 December about 00:45, $0.011). The two runs drew their texts at different times, so each is measured against BGE-M3 on its own texts; the last column is how much further ahead Qwen is with the instruction. Right one first, in %:

| Set | Values | With it: Qwen, ahead by | Without: Qwen, ahead by | The instruction adds |
|---|---|---|---|---|
| A picture's text, its post | 1,024 | 61.9, 3.1 | 60.1, 1.5 | +1.6 |
| | 512 | 60.4, 2.3 | 58.9, 0.3 | +2.0 |
| | 256 | 59.8, 2.5 | 58.1, 0.7 | +1.8 |
| A comment, its post | 1,024 | 10.0, 2.9 | 9.7, 3.1 | −0.2 |
| | 512 | 8.6, 2.5 | 9.1, 3.1 | −0.6 |
| | 256 | 8.0, 2.4 | 7.6, 1.6 | +0.8 |
| First half of a post, its second | 1,024 | 56.9, 2.9 | 57.6, 2.1 | +0.8 |
| | 512 | 57.0, 3.5 | 55.8, 2.6 | +0.9 |
| | 256 | 54.9, 4.5 | 55.4, 5.4 | −0.9 |

- **None of these is proven:** two such runs can differ by 2 to 3 points by chance. And all three sets look for a text with a text, not with a few typed words.
- **The public questions are nearest to a typed search,** and there it is ahead at every length. The sets are small, so that is a hint, not a proof (the platform, 27 December, right one first in %, `halves` / `questions` / short):

  | Values | With it | Without |
  |---|---|---|
  | 1,024 | 85.2 / 93.9 / 97.3 | 83.1 / 91.8 / 98.0 |
  | 512 | 84.0 / 93.2 / 96.7 | 82.7 / 91.9 / 97.8 |
  | 256 | 81.7 / 93.0 / 96.3 | 79.6 / 89.0 / 97.1 |

  The short set compares a question in Iraqi with the same one in formal Arabic: like with like, where the instruction takes 0.7 to 1.1 points.
- **The model's makers** say the same: leaving it out costs 1 to 5 % in most searches ([the model's page](https://huggingface.co/Qwen/Qwen3-Embedding-8B)).
- **The choice of the model stands without it too.** At 1,024 values Qwen is ahead in all three sets, proven for comments only.
- **When the portal has real searches,** 50 of them read by a person decide better than all of this.

### An outside model

Qwen3-Embedding-8B (Alibaba, Apache 2.0) is too large for our CPUs; DeepInfra runs it for $0.01 a million tokens. On the public texts (measured by the platform, 27 December, 8 bits a value, no instruction before searches), how often the right one comes first, in %:

| Model | Values | `halves` | `questions` | short |
|---|---|---|---|---|
| Qwen3-Embedding-8B | 1,024 | 82.9 | 92.0 | 97.8 |
| | 256 | 79.0 | 89.4 | 97.2 |
| OpenAI large | 1,024 | 76.5 | 77.4 | 96.1 |
| Arctic L v2 | 1,024 | 72.0 | 80.3 | 96.7 |

- **At 256 values it is still ahead of all others at 1,024,** so its vectors might need a quarter of the disk.
- **What it would cost** by its price: about $10 once for everything older (1,005 million tokens) and about $1 on a busy day (109 million).
- **Measured at DeepInfra with public texts** (the platform, 20:04): with the instruction before searches 85.2 / 93.9 / 97.3 at 1,024 values and 84.0 / 93.2 / 96.7 at 512. With 128 requests of 64 texts side by side 5,000 short texts a second, and none refused.
- **What it changes:** our texts go to one more company, and when it is down, texts wait. Its documentation says it keeps no texts and trains nothing with them; where its servers stand isn't said.

**The check with our own texts** (`sb-analysis vectors check`; the chart's `vectorsCheck`, off). Both models get the same texts of ours. In each set what is right is known, so nobody has to judge:

| Set | The question | Among |
|---|---|---|
| A picture's text | the text the AI read in a picture must find its own post | about 4,000 posts or more |
| A comment | a comment of at least 40 letters must find its own post | the same posts |
| Halves | the first half of one of our long posts must find its second half | the other halves |

- 1,500 questions in each, at most 5 of one page. Many comments say nothing about their post, so that set's figures will be low for both; only the difference counts.
- **It prints counts only:** how often the right one comes first and in the first 10, at 1,024 and 512 values, the difference with its 95% range, and our server's speed. No vector is kept.
- **It pays** OpenAI about $0.30 by estimate, at most $0.50, inside the day's budget and on its bill.

### The check's result

27 December, 17:09, on our server; 9,140 texts, $0.257 paid. How often the right one comes first, and in the first 10, in %:

| Set | Values | OpenAI large | BGE-M3 in 8 bits | Ours, points more (95%) |
|---|---|---|---|---|
| A picture's text, its post | 1,024 | 59.7 / 75.6 | 58.7 / 73.7 | −1.0 (−2.8 to +0.8) |
| | 512 | 58.7 / 74.7 | 58.5 / 72.1 | −0.2 (−1.9 to +1.6) |
| A comment, its post | 1,024 | 9.4 / 21.1 | 6.7 / 15.2 | −2.7 (−3.9 to −1.5) |
| | 512 | 8.8 / 20.1 | 5.9 / 13.9 | −2.9 (−4.1 to −1.5) |
| First half of a post, its second | 1,024 | 60.9 / 84.5 | 55.6 / 78.3 | −5.3 (−7.7 to −3.0) |
| | 512 | 60.5 / 83.0 | 54.6 / 78.5 | −5.9 (−8.3 to −3.6) |

- No difference shown for the text in pictures. OpenAI is really ahead for comments and halves, on halves by less than in the public set.
- **512 instead of 1,024 costs our model little:** 0.2, 0.8 and 1.0 points. So 512 is right for comments, where the bytes are. Posts, pictures and videos are few, so they keep 1,024.

**OpenAI's lengths** (the platform, 27 December; the same public sets):

| Model, values | `halves` | `questions` | short questions (Iraqi against formal Arabic) |
|---|---|---|---|
| `text-embedding-3-large`, 3,072 | 77.6 | 78.8 | 96.2 |
| 1,024 | 76.5 | 77.4 | 96.1 |
| 512 | 74.5 | 74.6 | 95.7 |
| 256 | 71.8 | 69.8 | 95.5 |
| `text-embedding-3-small`, 1,536 | 55.3 | 63.3 | 92.1 |

- **8 bits a value** cost at most half a point at every length. The small model is out.

## Order of work

1. The checks with our own texts: done, the model is chosen.
2. The contract event: done (v1.20.0). The tables, the hash columns, the topic, the writer and a login for the job (platform).
3. The job here: built.
4. On: pictures and videos since 27 December, 23:36, posts and comments since 28 December, about 00:48, with $10 a day until everything older is done; then $1.50 (the platform).
5. The old vectors in PostgreSQL (`analysis.embeddings`, OpenAI's) stay until the owner says they may go.
