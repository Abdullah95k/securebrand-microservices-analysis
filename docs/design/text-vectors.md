# Vectors for every text

*Design, 27 December 2026. Nothing of it is built. The model and the cost go to the owner first.*

**Asked by the owner** (27 Dec): vectors for everything: posts, comments, and the text the AI makes from images and videos.

**Today** (`analysis.embed`): only posts and comments the AI has read get one, from their own text, 1,024 values, one text at a time at the full price, kept in PostgreSQL (5.7 KB each with the index). Comments not read, and the text from pictures and videos, get none. Nothing reads the vectors yet.

## How it works

1. **ClickHouse is the source, not our database.** A job asks it for texts without a vector, a day at a time, sends them, and publishes the vectors. So old and new texts, posts, comments and pictures go the same way; live reading isn't touched; and a deletion here never waits for a vector.
2. **The same text once.** `comments`, `posts` and the picture and video results get a column with the text's hash, made by ClickHouse itself. A vector belongs to hash, piece and model, not to an item. An edited text has another hash, so it gets its own vector by itself.
3. **One text, one vector; nothing is joined together.** The description, the text in the image and the transcript each get their own. The text in a news picture is the post's real message; the description is one English sentence, so mixed together they would be neither.
4. **Long texts in pieces** of about 1,500 letters, cut at a sentence. Mostly transcripts: one vector for an hour of talk says little. (Today a text is cut off at 4,000 bytes, about 2,000 Arabic letters.)
5. **No vector** for a text with fewer than two letters.
6. **Order:** posts, pictures and videos, comments that were read (brands, hot pages, top), then the rest; the newest day first.
7. **All of it through OpenAI's batch API,** at half the price. Nothing needs a vector within minutes, so there is no quick way beside it until something does.
8. **PostgreSQL keeps only what is on its way:** the batches sent and the hashes in them. The finished file is published from the provider's answer straight away; after a crash it is published again, with the same key.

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

- **Length:** nothing in the code stands against 256 or 512. The price is the same at any length, so only quality decides, and the disk speaks for the short ones.
- **Price** with today's model: about $75 once and $8 a day (the platform's figures from measured tokens, 0.71 a letter, after the same text once and at half price). New texts fit in today's $10 a day.
- **How fast:** OpenAI limits the tokens waiting in batches, by what the account has bought in all: 20 million at $5, 500 million at $100. Everything once is about 1,150 million tokens, so with 20 million it is about 58 rounds. The limit is a setting, and the job sends nothing more while it is full.
- **The vectors made until now** are moved, not paid again, if the model stays: shortened here and published with their text's hash.

## The test before anything big

Two models' vectors can't be compared, so a later change means making all of them again.

**First figures** (the platform, 27 December; public Belebele texts, 898 questions each; how often the right text comes first, in %):

| Model, values | `halves` | `questions` | short questions (Iraqi against formal Arabic) |
|---|---|---|---|
| `text-embedding-3-large`, 3,072 | 77.6 | 78.8 | 96.2 |
| 1,024 | 76.5 | 77.4 | 96.1 |
| 512 | 74.5 | 74.6 | 95.7 |
| 256 | 71.8 | 69.8 | 95.5 |
| `text-embedding-3-small`, 1,536 | 55.3 | 63.3 | 92.1 |

- **8 bits a value** cost at most half a point at every length. **The small model is out.**
- Harrier 0.6B and BGE-M3 follow on the same three sets, with their speed on short texts.
- **Our own set** comes next: the text in a picture must find its own post among a few thousand. It needs no judge, and it is our kind of text.
- **One paid pass a model:** the shorter lengths are cut from the long vector here. A few texts are asked for at 256 as well, to check that this is the same.
- **Decides:** how often the right text comes first, on `halves` first, as before. The shortest length that isn't clearly worse is taken.
- **Who runs it:** the owner said yes on 27 December, up to $1. The platform session runs the public sets itself. Our own set is a Job here for the two best models: off by default, at most $0.50, counts only in the log.

## Order of work

1. `comments-kept.md`, step A.
2. The test with our own texts.
3. After the owner's choice: the hash columns, the table and the contract event (platform), the job here.
4. Trial with pictures and videos (about 0.4 million texts, a few dollars at most), then posts, then comments.
