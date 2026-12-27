# Vectors for every text

*Design, 27 December 2026. Built: the vector server, the check with our own texts (run on 27 December; it can now compare several models) and a measurement of the speed alone, all off. The rest isn't.*

**Asked by the owner** (27 Dec): vectors for everything: posts, comments, and the text the AI makes from images and videos.

**The model** (the owner's D-154, 27 Dec): our own, BGE-M3 on our own server, in place of OpenAI's, if the check with our own texts confirms it. It ran on 27 December ([result](#the-checks-result)): as good for the text in pictures, a little behind for comments and for halves of posts. That evening the owner asked for a better and a faster one, and at 19:40 chose **Qwen3-Embedding-8B at DeepInfra**, an outside service, if the check with our own texts confirms it ([figures](#an-outside-model)). Until then nothing is decided for good. What follows holds for any model, but its figures, the lengths of 1,024 and 512, and "no text leaves the cluster" are BGE-M3's.

**Today** (`analysis.embed`): only posts and comments the AI has read get one, from their own text, 1,024 values, one text at a time at the full price, kept in PostgreSQL (5.7 KB each with the index). Comments not read, and the text from pictures and videos, get none. Nothing reads the vectors yet.

## How it works

1. **ClickHouse is the source, not our database.** A job asks it for texts without a vector, a day at a time, sends them, and publishes the vectors. So old and new texts, posts, comments and pictures go the same way; live reading isn't touched; and a deletion here never waits for a vector.
2. **The same text once.** `comments`, `posts` and the picture and video results get a column with the text's hash, made by ClickHouse itself. A vector belongs to hash, piece and model, not to an item. An edited text has another hash, so it gets its own vector by itself.
3. **One text, one vector; nothing is joined together.** The description, the text in the image and the transcript each get their own. The text in a news picture is the post's real message; the description is one English sentence, so mixed together they would be neither.
4. **Long texts in pieces** of about 1,500 letters, cut at a sentence. Mostly transcripts: one vector for an hour of talk says little. (Today a text is cut off at 4,000 bytes, about 2,000 Arabic letters.)
5. **No vector** for a text with fewer than two letters.
6. **Order** (the platform, 27 December): new texts of every kind first; then the old ones: posts, pictures and videos, comments that were read, the rest, the newest day first. So a slow day only delays old comments.
   - The job asks ClickHouse for a page of up to 100,000 texts at a time, about once in 15 minutes to an hour, because each question reads a month's rows once. It sends the page sorted by length: that is where much of the speed comes from.
7. **Our own server makes them** (`deploy/embed`, next section), 512 texts at a time. No text leaves the cluster, and there is no bill and no batch to wait for.
8. **PostgreSQL keeps nothing of it but how far the job is.** A vector is published as soon as it is made; after a crash the last few are made again, with the same key. The vectors in `analysis.embeddings` are another model's: they are made again, not moved.

## The server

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

## Contract event (proposal, `analysis.text_vectors.v1`)

One record for each vector. Key: `text_hash`, `piece`, `dims`, `model`.

| Field | What |
|---|---|
| `text_hash` | 16 bytes, as ClickHouse gave it (`sipHash128(text)`, a column of its own on `posts`, `comments` and the picture and video results). We send it back unchanged and never compute it, so both sides can't differ. |
| `piece`, `pieces` | 0 and 1 for a whole text; for a long one, which piece and of how many. |
| `from`, `to` | a piece's place in the text, in letters; empty for a whole text. |
| `model` | the model and its form, as `bge-m3-int8`. |
| `dims` | how many values: with BGE-M3 1,024 (posts, pictures, videos) or 512 (comments). |
| `vector` | `dims` bytes: each value in 8 bits, by the vector's own largest. Cosine similarity needs no scale. |
| `made_at` | when it was made. |

No text, no item ID, no account.

**Two tables in ClickHouse,** one for each length, both ordered by `text_hash, piece`. A text that is both a post and a comment gets one vector in each; the job looks for what is missing in each table by itself.

**A limit of ClickHouse 26.8** (tried on 27 December): its vector index takes 32-bit, 64-bit or BFloat16 values only, not 8-bit ones. Without an index, comparing one vector of 512 values with 300,000 others takes 0.3 seconds with 2 threads, so about 20 seconds with 20 million. That is enough for reports and groups. If a page of the portal ever has to search all comments at once, a BFloat16 column with an index can be derived from the same vectors (twice the bytes, and the index wants memory).

**Erasure:** when the last item with a text is erased, its vector goes too. That is a step in ClickHouse.

## Size and price

About 22.5 million different texts once, and about 3.6 million a day (5 million new comments a day, 71 % of them different).

| Values, 8 bits each | Bytes each | Once | A day | A year |
|---|---|---|---|---|
| 1,024 | 1,024 | 23 GB | 3.7 GB | 1.3 TB |
| 512 | 512 | 12 GB | 1.8 GB | 0.7 TB |
| 256 | 256 | 6 GB | 0.9 GB | 0.3 TB |

16 bits a value take twice that and find nothing more (below).

- **Length** (the platform's proposal; right for BGE-M3 by the check, to be looked at again with another model): 1,024 values for posts and for the text from pictures and videos, 512 for comments. A vector of 1,024 cut to its first 512 can be compared with a comment's. That is about 13 GB once and 0.7 TB a year, as nearly all texts are comments.
- **Price:** none but the server's time. (OpenAI's would have been about $75 once and $8 a day.)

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
- **What it changes:** our texts go to one more company, and when it is down, texts wait. BGE-M3 can't fill in, because two models' vectors can't be compared.
- **Built for the check** (off): the instruction before searches, requests side by side, and errors that never hold a text ([runbook](../runbooks/analysis.md#vectors-our-own-model-d-154)). The job that makes all vectors comes after the check.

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

1. The check with our own texts: done. Then the speed alone, with 4 and with 8 threads (platform).
2. The contract event, the table and the hash columns (platform).
3. The job here, and the server in the chart for good.
4. Trial with pictures and videos (about 0.4 million texts), then posts, then comments.
