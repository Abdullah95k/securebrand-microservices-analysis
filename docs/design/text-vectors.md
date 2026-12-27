# Vectors for every text

*Design, 27 December 2026. Built: the vector server and the check with our own texts, both off. The rest isn't.*

**Asked by the owner** (27 Dec): vectors for everything: posts, comments, and the text the AI makes from images and videos.

**The model** (the owner's D-154, 27 Dec): our own, BGE-M3 on our own server, in place of OpenAI's, if the check with our own texts below confirms it. If it is clearly worse there, the question goes back to the owner.

**Today** (`analysis.embed`): only posts and comments the AI has read get one, from their own text, 1,024 values, one text at a time at the full price, kept in PostgreSQL (5.7 KB each with the index). Comments not read, and the text from pictures and videos, get none. Nothing reads the vectors yet.

## How it works

1. **ClickHouse is the source, not our database.** A job asks it for texts without a vector, a day at a time, sends them, and publishes the vectors. So old and new texts, posts, comments and pictures go the same way; live reading isn't touched; and a deletion here never waits for a vector.
2. **The same text once.** `comments`, `posts` and the picture and video results get a column with the text's hash, made by ClickHouse itself. A vector belongs to hash, piece and model, not to an item. An edited text has another hash, so it gets its own vector by itself.
3. **One text, one vector; nothing is joined together.** The description, the text in the image and the transcript each get their own. The text in a news picture is the post's real message; the description is one English sentence, so mixed together they would be neither.
4. **Long texts in pieces** of about 1,500 letters, cut at a sentence. Mostly transcripts: one vector for an hour of talk says little. (Today a text is cut off at 4,000 bytes, about 2,000 Arabic letters.)
5. **No vector** for a text with fewer than two letters.
6. **Order:** posts, pictures and videos, comments that were read (brands, hot pages, top), then the rest; the newest day first.
7. **Our own server makes them** (`deploy/embed`, next section), a few texts at a time. No text leaves the cluster, and there is no bill and no batch to wait for.
8. **PostgreSQL keeps nothing of it but how far the job is.** A vector is published as soon as it is made; after a crash the last few are made again, with the same key. The vectors in `analysis.embeddings` are another model's: they are made again, not moved.

## The server

- **What it is:** BGE-M3 (BAAI, MIT licence) with its weights in 8 bits, ONNX Runtime on CPU, in an image of its own (`deploy/docker/Dockerfile --target analysis-embed`). The 8-bit file is made in the image's build from the ONNX file BAAI publishes (`deploy/embed/convert.py`) and compared by its SHA-256. It is 570 MB, so nothing is downloaded at a start.
- **Asked** as text-embeddings-inference is (`POST /embed`), so `internal/embed`'s client works with either.
- **Needs** 1.6 GB of memory, whatever the texts' length (measured). 4 threads, with little CPU requested, so that collecting goes first when the machine is busy.
- **Nothing goes out:** the library that runs the model (onnxruntime 1.32) sends usage events to Microsoft unless it is told not to. The server and its image tell it (`ORT_DISABLE_TELEMETRY=1`). Checked on 27 Dec: three tries to connect without it, none with it, and the same vectors.
- **Speed** (4 threads in this session's container, 27 Dec): texts of 61 letters 70 to 75 a second, of 193 letters 26, of 1,500 letters 3. The platform's machine did 99 a second with 61 letters. Our server's own speed comes out of the check.
- **What that means:** 3.6 million different texts a day take 10 to 14 hours of 4 threads every day. All old texts once, in the hours left, take about 5 to 9 days. If that is too much beside collecting, pictures, posts and read comments go first (the order above), and the rest waits.
- **A text's vector isn't quite the same every time:** the 8-bit ranges are taken over the texts that run together, so one text alone and among others is 0.98 alike (middle value; the least of 512 was 0.95). The figures below include that.

## Contract event (proposal, `analysis.text_vectors.v1`)

Key: hash, piece, model. Fields: `text_hash`, `piece` (0 for a whole text), `from` and `to` (letters, for a piece), `model`, `dims`, `vector` (bytes, 32-bit numbers; ClickHouse shortens them to its column's type), `made_at`. No text, no item ID, no account.

**Erasure:** when the last item with a text is erased, its vector goes too. That is a step in ClickHouse.

## Size and price

About 22.5 million different texts once, and about 3.6 million a day (5 million new comments a day, 71 % of them different).

| Values, 8 bits each | Bytes each | Once | A day | A year |
|---|---|---|---|---|
| 1,024 | 1,024 | 23 GB | 3.7 GB | 1.3 TB |
| 512 | 512 | 12 GB | 1.8 GB | 0.7 TB |
| 256 | 256 | 6 GB | 0.9 GB | 0.3 TB |

16 bits a value take twice that and find nothing more (below).

- **Length** (the platform's proposal, if the check doesn't speak against it): 1,024 values for posts and for the text from pictures and videos, 512 for comments. A vector of 1,024 cut to its first 512 can be compared with a comment's. That is about 13 GB once and 0.7 TB a year, as nearly all texts are comments.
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

**The check with our own texts** (`sb-analysis vectors check`; the chart's `vectorsCheck`, off). Both models get the same texts of ours. In each set what is right is known, so nobody has to judge:

| Set | The question | Among |
|---|---|---|
| A picture's text | the text the AI read in a picture must find its own post | about 4,000 posts or more |
| A comment | a comment of at least 40 letters must find its own post | the same posts |
| Halves | the first half of one of our long posts must find its second half | the other halves |

- 1,500 questions in each, at most 5 of one page. Many comments say nothing about their post, so that set's figures will be low for both; only the difference counts.
- **It prints counts only:** how often the right one comes first and in the first 10, at 1,024 and 512 values, the difference with its 95% range, and our server's speed. No vector is kept.
- **It pays** OpenAI about $0.30 by estimate, at most $0.50, inside the day's budget and on its bill.
- **Decides:** if BGE-M3 is not clearly worse, it is the model. OpenAI is ahead on `halves` in the public set, so our own halves are the ones to look at.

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

1. The check with our own texts, before the later parts of `comments-kept.md`: everything about vectors waits for it.
2. The contract event, the table and the hash columns (platform).
3. The job here, and the server in the chart for good.
4. Trial with pictures and videos (about 0.4 million texts), then posts, then comments.
