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

| Values | Bytes each | Once | A day | A year |
|---|---|---|---|---|
| 1,024, 16-bit | 2,048 | 46 GB | 7.4 GB | 2.7 TB |
| 512, 16-bit | 1,024 | 23 GB | 3.7 GB | 1.3 TB |
| 256, 16-bit | 512 | 12 GB | 1.8 GB | 0.7 TB |
| 256, 8-bit | 256 | 6 GB | 0.9 GB | 0.3 TB |

- **Length:** nothing in the code stands against 256 or 512. The price is the same at any length, so only quality decides, and the disk speaks for the short ones.
- **Price** with today's model, from the platform's estimate ($170 to $215 once, $18 to $23 a day), after the same text once and the half price: about $60 to $75 once and $6 to $8 a day. New texts would fit in today's $10 a day.
- **The vectors made until now** are moved, not paid again, if the model stays: shortened here and published with their text's hash.

## The test before anything big

Two models' vectors can't be compared, so a later change means making all of them again. `text-embedding-3-large` was chosen on 20 December from public figures; **we have never measured it on Iraqi text.** Our own candidates are measured ([`evaluation.md`](../analysis/evaluation.md), "Embeddings").

- **Sets:** the two Belebele sets as before, and one of our own: the text in a picture must find its own post among a few thousand. It needs no judge, and it is our kind of text.
- **Models:** `text-embedding-3-large` and `-small`, Harrier 0.6B and BGE-M3, each at 1,024, 512 and 256 values.
- **One paid pass a model:** the shorter lengths are cut from the long vector here. A few texts are asked for at 256 as well, to check that this is the same.
- **Decides:** how often the right text comes first, on `halves` first, as before. The shortest length that isn't clearly worse is taken.
- **Who runs it:** the owner said yes on 27 December, up to $1. The platform session runs the public sets itself, with a third one of short texts (an Iraqi question against the same question in formal Arabic), because comments are short. Our own set is a Job here for the two best models: off by default, at most $0.50, counts only in the log.

## Order of work

1. `comments-kept.md`, step A.
2. The test with our own texts.
3. After the owner's choice: the hash columns, the table and the contract event (platform), the job here.
4. Trial with pictures and videos (about 0.4 million texts, a few dollars at most), then posts, then comments.
