# REQ-028: face recognition, with unknown people grouped — design note

*sb-analysis, 20 December 2026, for the master session. The owner's D-095 (this replaces D-061's "face identification off"). Platform request: `docs/requests/REQ-028-face-recognition.md` (platform commit `bfab315`).*

> "I want all faces to be checked and ones we know we connect them to the person, while the ones we dont know we keep all the photos of the same person groups as unknown person with id number which we can either connect to another defined person or define them as a new person." (the owner)

This note proposes the design, the contract shape, a CPU and storage estimate and a PR plan. The master's answers to section 9 are under it. **F1 is built** (section 11), and so are **F2a**, the faces of images (section 12), **F2b**, the faces of videos (section 13), **F2c**, commenters' avatars (section 14), **F3a**, the unknown groups and possible matches (section 15), and **F3b**, the actions (section 16), the calibration (section 17) and the entity links (section 18), and **F4 part 1**, publishing the people, groups and proposals (section 19), **F4 part 2**, the faces of each media item (section 20), and **F5**, the portal's actions (section 21: part 1, the actions the engine already had; part 2, the rest, on contracts v1.11.0). The owner's **D-097** (20 Dec, through the master) answered the open points: the lawyer approved the plan, commenters' avatars are checked, and labelling, actions and calibration take the shape in section 14.

## In one paragraph

A small face server in the cluster runs OpenCV's YuNet (finds faces) and SFace (turns each face into 128 numbers) on CPU. The media worker already holds every image and video frame for a few seconds before it acknowledges the file. While it does, it sends the file to the face server. It stores each usable face with its box, quality, vector and a small crop, and counts the faces too small or blurred to compare. Each face is then compared with the known people's faces, giving a link, a "possible match" or nothing. A face with no link joins the closest unknown group, or starts "Unknown person #N". A job proposes merges every few hours. A person links, defines, merges, moves faces out or marks "not a face" with the CLI (the portal later), and every action is kept. Results go to the portal and ClickHouse on three topics; the vectors never leave Postgres. No AI cost. Off by default.

## 1. Where faces are found

**Only the media worker can do it, and only before it acknowledges the file.** analysis keeps no image bytes: the collector deletes each file after the acknowledgement, or at its `delete_after` (72 hours by default). So:
- faces are found for files handled after the switch is turned on; files analysed before are gone;
- the portal can never show the original photo later, only the crop stored here (unless collectors keep originals, which is their decision).

**What is checked:** every image and video the media worker already handles (the request's list):

| Media | Today | Faces |
|---|---|---|
| Post images (`image/content`, fbs `photo`) | analysed | checked |
| Video frames (`video/content`, `video/attachment`, fbs `video`, `reel`, `comment_video`) | 8 frames at 512 px | checked on frames taken at 1024 px (below) |
| Comment images (`image/attachment`, `comment_photo`) | analysed, even outside the comment sample | checked |
| Covers (`image/cover`; about 80% of TikTok images) | analysed | checked |
| Profile pictures and banners of monitored accounts (D-061) | analysed | checked |
| YouTube thumbnails | analysed at 512 px | checked at full size |
| Commenters' avatars | skipped (D-061) | **checked, with no vision description** (D-097, section 14) |
| GIFs, stickers, audio, documents | skipped | not checked |

**Independent of the vision budget.** The image route's $21 daily line stops the paid vision call, and today the worker waits before even fetching the file. Faces cost nothing, so with faces on, a file waiting for the budget is fetched once for faces only. Its faces are stored, and the job stays pending for the vision call. When the budget allows, the file is fetched a second time. A file that expires before the vision call still has its faces.

**Duplicates.** A file with the same SHA-256 as one already checked reuses its faces, as the vision result is reused today. Faces belong to the file, and the file is linked to every media item that carries it, such as a reposted TikTok.

**Video.** The worker takes its 8 frames at 1024 px instead of 512 px, and shrinks them to 512 px for the vision call, so ffmpeg still runs once. The same person appears in many frames, so within one video only the best face per person is stored (faces of one video that match each other closely). The others are counted. A setting keeps every frame's faces instead (question 4).

## 2. The face server

- **Why a server:** analysis is pure Go, built with no C compiler. OpenCV's face models need OpenCV, a C++ library. Keeping them in a server of their own follows the speech-to-text and embedding servers: analysis calls them over HTTP, and the model can be swapped without touching analysis.
- **What it is:** a small Python service on `opencv-python-headless` (4.10 or later), with YuNet (`face_detection_yunet_2023mar.onnx`, MIT) and SFace (`face_recognition_sface_2021dec.onnx`, Apache 2.0) from OpenCV's model zoo. They are pinned by SHA-256 and built into its image in CI. It is a chart workload, `faces.enabled` (off), with one replica requesting 1 CPU and 1 GiB.
- **API:** `POST /v1/faces` with the image bytes. The answer has:
  - the model names;
  - the image size;
  - per face: the box, the 5 landmarks, the detection score, a quality figure (sharpness and pose), the 128-number vector, and the aligned crop (112×112 JPEG).
- **Detection:** on a copy whose long side is 1280 px. Crops and vectors come from the original pixels.
- **Swapping the model later** (InsightFace's ArcFace, which needs a paid commercial licence): the same API with other model names.
  - Every vector is stored with its model.
  - The stored crop is aligned the way ArcFace expects (the same 5-point template, 112×112), so a re-embedding job can turn the crops into new vectors with no original image.
  - Matching only ever compares vectors of the same model.

## 3. What is kept on a face

- **Kept:** a face whose box is at least `min_face_px` (40) pixels on its short side at the original size, with a detection score of at least 0.8 and a sharpness and pose above set floors.
- **Skipped, but counted per file:** too small, too blurred, turned too far, and over `max_faces` (30 per image, the largest first).
- **Per face:**
  - the file's SHA-256, and for a video the frame and its time;
  - the box in original pixels, the landmarks, the detection score and the quality;
  - the vector (`halfvec(128)`, cosine);
  - the crop's object-storage key;
  - the model;
  - its unknown group, its person and its match score.
- **The crop** (about 5 KB) goes to a bucket analysis can write. Today analysis only reads from object storage (question 2).

## 4. Known people and unknown groups

**Known people.** A person has a name and an optional tracked entity (a politician, a brand's spokesperson). Their reference faces are faces a person confirmed: their best 50 by quality, kept in memory per model and compared directly, since known people are few.
- **Linked:** the best similarity to a person's reference faces is at least `link` (0.50 to start). The face is linked to that person, with its score.
- **Possible match:** the best similarity is between `possible` (0.40) and `link`. A "possible match" proposal goes to a person to confirm. The face still joins an unknown group.

**Unknown groups.** (The lines below are the first ones. Since 26 Dec they are stricter, and the centre no longer decides: see section 15 and the runbook.) A face that is not linked looks for its 10 nearest faces (HNSW index):
- **Joins a group** when at least two of those neighbours in the same group are at `join` (0.45) or above, and the face is that close to the group's centre too. A group with one face needs only that face. Checking against the centre stops a chain of look-alikes from pulling two people together.
- **Starts "Unknown person #N"** otherwise. N comes from a sequence and is never reused, so the number stays stable through merges: a merged group keeps its own number and points to the group it merged into.
- **Two groups close by:** the face joins the closer, and a merge proposal is recorded.

**The merge job** (every 6 hours) recomputes each changed group's centre. It proposes merges where two centres are at `merge` (0.55) or above, and possible matches between groups and known people. It never merges by itself.

**Thresholds.** The figures above are a cautious start: OpenCV's own figure for "same person" with SFace is 0.363. On small, blurred faces from social media, look-alikes match more often, and a false merge joins two people. The thresholds are settings. I propose a calibration before the first link counts: a person labels about 500 pairs from our own faces (about an hour) with `sb-analysis faces calibrate`, which prints the error rates at each threshold.

**Keeping search fast as faces pile up.** Most unknown people are seen once. The search index holds every face of groups with two or more faces, plus faces of single-face groups seen in the last `single_days` (90). Older single faces stay stored, and the merge job can still find them. This keeps the index at a size Postgres can hold in memory (section 7).

## 5. Actions (CLI first, the portal later)

| Command | Does |
|---|---|
| `sb-analysis faces person add --name N [--entity E]` | adds a known person |
| `sb-analysis faces link --group G --person P` | links an unknown group to a known person; its best faces become reference faces |
| `sb-analysis faces define --group G --name N [--entity E]` | defines an unknown group as a new person |
| `sb-analysis faces merge --group G --into H` | merges two groups (G points to H) |
| `sb-analysis faces move --face F (--group H \| --new)` | moves a wrong face out, to another group or a new one |
| `sb-analysis faces not-a-face --face F` | marks a false detection: never matched or shown again |
| `sb-analysis faces unlink --group G` | undoes a link |
| `sb-analysis faces proposals [--accept\|--reject ID]` | lists and decides merge and possible-match proposals |
| `sb-analysis faces show (--group G \| --person P)` | counts and crop keys, never a vector |

- Every action is kept in `analysis.face_actions`, with who, when and a note. Nothing is deleted: a merged group stays and points to its target, and a face moved out stays with its history.
- The portal later sends the same actions on a compacted topic from the client service, as planned for keyword pins.

## 6. Contract shape (proposal)

Three topics. **Vectors never go on Kafka**, and nor do the crops' bytes: records carry the crop's object key, and the portal reads crops through the client service.

1. **`analysis.media_faces.v1`**, compacted, keyed by `media_id`. One record per media item: its faces at the latest version.
   - Published when the media item is checked, and again only when a person moves a face out or marks one not a face. A merge or a link does not republish media, because records point to groups and the group topic carries those changes.
2. **`analysis.face_groups.v1`**, compacted, keyed by group ID. Every unknown group, with its number, state, person and merge target. Never a tombstone, because nothing is deleted.
3. **`analysis.persons.v1`**, compacted, keyed by person ID. Every known person.

To find who a face is: take its group from `media_faces`, follow `merged_into` on `face_groups` to the live group, and read its `person_id`. The face's own `person_id`, from a direct link, wins.

```proto
// MediaFaces: the faces found in one media item (owner D-095, REQ-028).
// Topic analysis.media_faces.v1, compacted, keyed by media_id.
message MediaFaces {
  string event_id = 1;
  string media_id = 2;
  string owner_id = 3;
  OwnerKind owner_kind = 4;
  string platform = 5;
  string account_id = 6;
  MediaType type = 7;
  MediaRole role = 8;
  // Frames checked: 1 for an image.
  uint32 frames = 9;
  // Faces found in all, and those skipped as too small, blurred, turned or
  // over the limit (counted, not kept).
  uint32 faces_found = 10;
  FaceSkips skipped = 11;
  repeated Face faces = 12;
  // Detection and embedding models ("yunet-2023mar", "sface-2021dec").
  string detector = 13;
  string embedder = 14;
  Provenance provenance = 15;
  // Grows by one with each change; keep the highest.
  uint32 version = 16;
}

message Face {
  string face_id = 1;          // "face:<n>"
  uint32 frame = 2;            // 0 for an image
  uint32 frame_ms = 3;         // video time of the frame
  // Box as fractions of the image (0 to 1): left, top, width, height.
  float left = 4;
  float top = 5;
  float width = 6;
  float height = 7;
  float detection_score = 8;
  float quality = 9;           // 0 to 1
  string group_id = 10;        // "fg:<N>": "Unknown person #N"
  string person_id = 11;       // "person:<n>", when linked
  FaceMatch match = 12;        // LINKED, POSSIBLE, UNKNOWN
  float match_score = 13;      // the similarity behind the match
  string crop_key = 14;        // object key of the 112x112 crop
}

message FaceSkips {
  uint32 small = 1;
  uint32 blurred = 2;
  uint32 turned = 3;
  uint32 over_limit = 4;
}

enum FaceMatch {
  FACE_MATCH_UNSPECIFIED = 0;
  FACE_MATCH_LINKED = 1;       // to a known person, at the link threshold
  FACE_MATCH_POSSIBLE = 2;     // grey zone: a person confirms
  FACE_MATCH_UNKNOWN = 3;      // in an unknown group only
}

// FaceGroup: one group of faces of the same unknown person.
// Topic analysis.face_groups.v1, compacted, keyed by group_id.
message FaceGroup {
  string event_id = 1;
  string group_id = 2;         // "fg:<N>"
  uint64 number = 3;           // N in "Unknown person #N"; never reused
  FaceGroupState state = 4;    // OPEN, LINKED, MERGED, NOT_FACES
  string person_id = 5;        // when linked or defined
  string merged_into = 6;      // when merged
  uint32 faces = 7;
  uint32 media = 8;
  string cover_face_id = 9;    // its best face, for a thumbnail
  google.protobuf.Timestamp first_seen_at = 10;
  google.protobuf.Timestamp last_seen_at = 11;
  Provenance provenance = 12;
  uint32 version = 13;
}

// Person: a known person faces are linked to.
// Topic analysis.persons.v1, compacted, keyed by person_id.
message Person {
  string event_id = 1;
  string person_id = 2;        // "person:<n>"
  string name = 3;
  string entity_id = 4;        // a tracked entity, if any
  uint32 reference_faces = 5;
  uint32 groups = 6;
  google.protobuf.Timestamp created_at = 7;
  Provenance provenance = 8;
  uint32 version = 9;
}
```

- **Not on Kafka:** vectors, proposals and actions. These stay in Postgres; the portal reaches proposals through the client service when it gets the Unknown people page.
- **`MediaAnalysis.people_count`** (the vision model's count) stays as it is.
- **The vision prompt keeps "never identify anyone from their face".** The model still names no one; identity comes only from this matching and from people's actions.

## 7. CPU and storage estimate

These are estimates to be measured in PR F1. They rest on an average of **0.8 detectable faces per image, 0.5 kept**, and **about 1.5 distinct people per video**. The master can check the first figure from ClickHouse: the average of `analysis.media.v1`'s `people_count` (question 1).

**CPU per item** (one core, OpenCV DNN):
- an image: about 35 ms (decoding, about 10 ms for detection, about 8 ms per face);
- a video: about 0.5 s (8 frames at 1024 px, and ffmpeg's extra scale).

Matching in Postgres takes about 2 to 5 ms per face.

**Per kept face:**
- in Postgres, about 1 KB: about 200 bytes of row, 264 bytes of `halfvec(128)`, and about 500 bytes of index;
- in object storage, about 5 KB of crop.

| Volume per day | Faces kept | Face server CPU | Postgres | Crops |
|---|---|---|---|---|
| **A.** Today's analysis rate: 35k images, 5k videos | about 25k | 0.04 cores on average | 25 MB a day, about 9 GB a year | 125 MB a day, about 45 GB a year |
| **B.** All media announced in the TikTok catch-up, with YouTube thumbnails: 175k images, 90k videos | about 220k | 0.6 cores on average, about 2 at peak | 220 MB a day, about 80 GB a year | 1.1 GB a day, about 400 GB a year |
| **B** with every frame's faces kept (no per-video dedupe) | about 430k | the same | about 160 GB a year | about 790 GB a year |

- **Search index:** with section 4's rule (all faces of repeated people, plus single faces of the last 90 days), the index holds about 2 million faces at A (about 1 GB) and about 20 million at B (about 10 GB). For speed it should fit in Postgres's memory. At B this needs memory planned for Postgres, or a vector store of its own later.
- **The face server:**
  - one replica requesting 1 CPU and 1 GiB is enough at A;
  - two replicas with 2 CPU each at B.
- **The media worker:** the face call adds 50 to 500 ms to a file that takes about 5 s today.
- **No AI cost:** the vision budget is unchanged. The extra cost is the server's CPU, Postgres storage, and the crops' bucket.
- **Commenters' avatars (D-097):** the master expects hundreds of thousands to about a million small images, sent once per commenter and again when a picture changes. At about 50 ms each on the face server (small images; the measured mix averaged 106 ms), a million is about 14 CPU-hours: 3 to 4 hours on B's two 2-CPU replicas. With about 0.5 faces kept each (many avatars are logos, cartoons or too small), that is about 500k faces: about 0.5 GB in Postgres and 2.5 GB of crops, within B. The master confirmed the million is a total, then tens of thousands a day, so this holds; a daily cap (section 14) guards it.

## 8. PR plan

| PR | What | Needs | Size |
|---|---|---|---|
| F1 | The face server (Python, OpenCV, pinned models, its image built in CI, a chart workload, off), the Go client, `analysis.faces` settings, and a benchmark that measures section 7's per-item figures. | — | About a day. |
| F2 | Finding and keeping faces in the media worker: migration (files, faces, links to media), crops to the bucket, quality filter and counts, 1024 px frames, per-video dedupe, faces before the vision budget, reuse by SHA-256, metrics, runbook. Erasure in apply mode deletes an erased subject's faces and crops; in record mode nothing changes. | F1; the bucket (question 2) | About a day and a half. |
| F3 | Known people and unknown groups: people, numbered groups, matching (link, possible, join, new), the merge job, the CLI actions, every action kept, `faces calibrate`. | F2 | About a day and a half. |
| F4 | Publishing the three topics through the outbox, with conformance checks and an end-to-end test. | F3; the contracts change | About a day. |
| F5 (later) | Actions from the portal (a topic from the client service), re-embedding for a new model. | The portal | — |

Off by default throughout: `analysis.faces.enabled` and the chart's `faces.enabled`.

## 9. Questions for the master

1. **Planned volume:** which daily volume should the sizing assume (A, B, or another)? And the average `people_count` from ClickHouse, to firm up the 0.8 faces per image.
2. **A bucket for crops:** analysis needs write access to one bucket (name, credentials). Is it kept forever, as the results are? Crops are biometric data too (below).
3. **Commenters' avatars:** D-061 skips them. Are they checked for faces now?
4. **Video frames:** keep only the best face per person per video (the default proposed), or every frame's faces?
5. **Contract:** are the three topics and the shape above acceptable? Vectors stay off Kafka.
6. **Calibration:** may the first links wait until a person has labelled about 500 pairs? Until then, matches would show only as possible matches.

**The master's answers (20 Dec):**
1. Size for B, all announced media (175k images and 90k videos a day). No ClickHouse is live yet, so the 0.8 faces per image stays an assumption, to be measured in F2.
2. A new bucket, `securebrand-prod-faces`, on the cluster's Garage, with no expiry rule. Crops are kept forever, like results, and go in the nightly copy to B2. analysis's S3 key gets read and write on it, and the client service gets read. The name arrives as `S3_BUCKET_FACES` in `platform-credentials`.
3. Commenters' avatars: not now (D-061 stands). It is the owner's call, put to them with the legal points.
4. Video: the best face per person per video, with that face's frame time (`Face.frame_ms`).
5. The three topics and section 6's shape are accepted. The master makes the contracts change (v1.8.0) before F4.
6. Calibration first: only possible matches until about 500 pairs are labelled.

**The owner's D-097 (20 Dec, through the master)** replaces answer 3: commenters' profile pictures are checked for faces, without the paid vision description. Its other points are in sections 10 and 14.

## 10. Legal points for the owner (flagged, not decided)

**Settled by D-097 (20 Dec):** the owner's lawyer approved the plan, which covers the points below, including D-061's review condition for face results. They stay here as the record of what was put to the owner. Whether production erasure moves from record to apply mode is a separate approval; record mode stays until the master says otherwise.

- **Biometric data.** Face vectors and face crops are biometric data. In many countries this carries the highest legal risk of anything collected. The owner set this aside under D-092; this note only records it again.
- **Private persons.** The groups will hold private people: commenters' photos, people in the background of posts. Today analysis drops private persons' names (`person_private`). Here it would keep their faces and group them, without a name.
- **D-061's review condition.** D-061 had a lawyer review the profile-picture results before any client sees them. Does that apply to face results?
- **Model and training data.** The models' licences are MIT and Apache 2.0. The terms of the data they were trained on are worth a look by the lawyer before any commercial use. ArcFace needs a paid licence.
- **Erasure.** In apply mode the erased subject's faces and crops are deleted (F2). Record mode, production's mode today, keeps them.

## 11. Built: F1

The face server, its client, the settings and a benchmark. Off by default; nothing calls it yet but the commands. Runbook: "Faces (REQ-028)".
- **The server** (`deploy/faces/server.py`): Python's standard HTTP server with OpenCV 4.12.0.88 and numpy 2.2.6. It is the image `--target analysis-faces` (debian:12-slim). YuNet and SFace come from OpenCV's repositories on Hugging Face, each pinned to a commit and a SHA-256 (`ADD --checksum`).
  - `POST /v1/faces` takes the settings as query parameters, so they change without a new image.
  - Faces are checked in this order: too small, turned, over the limit, then blurred. Each check is made before the work it saves: a face over the limit is never cropped, and a blurred one is never embedded.
  - Vectors are L2-normalised.
- **The client** (`internal/faces`) refuses an answer it can't store as it is: another model, another vector length, a vector not normalised, a crop that isn't a JPEG, or an empty box. An image the server can't read, and a refused request, are final errors. Anything else may pass on a retry.
- **Settings:** `analysis.faces` (the defaults of section 3; `min_sharpness` is 0 until F2 measures real faces).
- **Chart:** `faces.enabled`, `faces.replicas`, `faces.workers`, `faces.threads`, `faces.resources` (1 CPU, 1 GiB).
- **Benchmark:** `sb-analysis faces bench`. It prints timings and the kept faces' size, score, yaw, sharpness and quality, from which F2 sets the floors.
- **Checked in CI** (the images job):
  - the image builds, and its own tests pass inside it;
  - with the real models, a public-domain portrait (NASA's, shipped with scikit-image) gives one face;
  - the same face again (as a JPEG, three times as large, mirrored) gives similar vectors;
  - a quarter-size copy's face is counted as too small, a plain picture has none, and a non-image is refused;
  - the bench gives a first figure on one CPU.
- **Section 6 is unchanged.**

**First measurement** (CI, the real models, 1 CPU, 1 worker, public-domain pictures):
- per image: about 9 ms to decode, 21 ms to find faces at up to 1280 px (166 ms at the 95th percentile, from a 2048 px picture), and 26 ms to align and embed each face;
- about 10 images a second for this mix;
- the same face matched itself at 0.996 as a JPEG, 0.968 at three times the size and 0.947 mirrored.

Section 7's estimate (about 35 ms an image) holds for images of 1280 px or less. Embedding is slower than estimated (26 ms a face, not 8).

## 12. Built: F2a (faces of images)

F2 is split in two: F2a (images) and F2b (video frames at 1024 px, the best face per person per video with `frame_ms`).
- **Which files:** every image the media worker analyses (section 1's table, less videos). It sends the file's own bytes at full size, or its JPEG conversion for HEIC and AVIF, which OpenCV can't read.
- **When:** after the file is read, before the paid vision call.
  - With the vision budget spent, the worker fetches the file for its faces alone, then sends it back to wait for the budget. When the file comes back, its faces are known and it isn't sent again.
  - A file whose vision result is reused (the same SHA-256) is only linked to the faces already kept, or fetched for them if faces were off when it was first analysed.
- **Failures:**
  - The server unreachable or failing, or a crop not written: the file goes back to the queue (`analysis.faces.retry_after`, 2 minutes) without losing a try and before its vision call. Within `media.video.frames_only_within` of its deadline (at least an hour), it goes on without its faces. The STT server follows the same rule.
  - A file the server can't read is kept as `unreadable`, so it isn't sent again. One it refuses (too large) is analysed without faces.
- **Stored:**
  - `analysis.face_files` (per SHA-256: the models, the size, found, kept and skipped counts) and `analysis.face_media` (each media item carrying the file, with its source and owning item), from migration 00023.
  - `analysis.faces` (section 3's fields, the vector as `halfvec(128)`), made by the media role at start, as the embed role makes `analysis.embeddings`. No index yet: F3 adds the HNSW index with the matching.
  - The crops in the faces bucket as `<sha256>/<n>.jpg`. The same file always gives the same keys, so a retry writes over its own crops.
- **Erasure:**
  - Apply mode unlinks the subject's media.
  - A file no other media carries goes, with its faces, and its crop keys wait in `analysis.face_crop_deletes`. The media role deletes those crops within a minute, since the bucket can't be part of the database transaction.
  - A file another person's media still carries (a repost) stays.
  - Record mode changes nothing.
- **Off by default.** With `faces.enabled`, the pods still start without `S3_BUCKET_FACES` or pgvector: the media role logs `faces off` and analyses as before.
- **Not yet:** video frames (F2b, section 13); the sharpness floor (`min_sharpness` stays 0 until the stored faces of a first day are measured); matching, groups and actions (F3); publishing (F4).

## 13. Built: F2b (faces of videos)

- **Frames:** the worker already takes up to `media.video.max_frames` (8) evenly spaced frames for a video's vision call, with one ffmpeg run. With faces on, it takes them at `analysis.faces.frame_side` (1024) on the long side, never larger than the video itself (and never below `media.video.frame_side`, so the vision input doesn't change). Each frame goes to the face server; the vision call gets them shrunk to `media.video.frame_side` (512), so its cost is unchanged.
- **Each frame's time** (`frame_ms`) is the step of the even spacing: frame *i* at about *i* × interval (the length, capped at `media.video.max_seconds`, divided by `max_frames`, at least a second).
- **The best face per person per video** (the master's answer 4): the faces of all the frames, best quality first; a face whose similarity to one kept already is `analysis.faces.video_same` (0.6) or more is the same person and is counted as a `duplicate` (new column `analysis.face_files.duplicate`, migration 00024; `sb_analysis_faces_total{outcome="duplicate"}`). `analysis.faces.video_dedupe: false` keeps every frame's faces. 0.6 is a first guess, above SFace's usual 0.363 line because faces of one video are more alike than faces across files; the F3 calibration sets it.
- **Stored** as for images, plus `frame_ms`. `face_files.frames` counts the frames read, and its width and height are the frames', which the boxes use. Crops as `<sha256>/f<frame>-<n>.jpg`. A video without an announced SHA-256 is keyed by its file's.
- **Failures:** a frame the server can't read or refuses is passed over. A video none of whose frames it reads is kept as `unreadable`, unless it refused one (then nothing is kept, as for an image). The server unreachable, or a crop not written, sends the video back to the queue as for an image; the STT slot it held is freed.
- **Before the budget, and on reuse:** a video is fetched and its frames taken (without the audio) for its faces alone, once, as for an image.
- **Not yet:** the sharpness floor; matching, groups and actions (F3); publishing (F4).

## 14. Built: F2c (commenters' avatars), and F3's shape from D-097

**F2c.** A profile picture of an account that isn't monitored (a commenter's: `MediaRole PROFILE_PICTURE`, owned by the commenter's account) has its faces looked for, linked to that account as the file's source. It gets no vision description: D-061 stands for that, as the owner hasn't approved the cost. It is acknowledged as before (`SKIPPED`, `policy:not_monitored`), so nothing changes for the collectors. The server down sends it back to the queue without losing a try, as for any file. Banners of accounts that aren't monitored stay skipped.
- **A daily cap** (the master's request, 20 Dec): `analysis.faces.avatar_daily_cap` (200,000) pictures sent a day (Iraq time), all media pods together, counted in `analysis.face_avatar_days` (migration 00025). A picture looked at before (the same SHA-256, such as a platform's default avatar) is only linked and uses none of the cap; one the server can't take now gives its slot back. Over the cap, a picture waits for the next day without losing a try; near its deadline it is acknowledged without its faces. 0 turns commenters' pictures off. Counts: `sb_analysis_face_avatars_total{outcome}` (checked, reused, capped, dropped). **Since 26 Dec the owner's order for it:** regular commenters first (`analysis.faces.avatar_first`; the runbook has the rule).
- **The backlog** (the master): about a million commenters once the backlog is saved, then tens of thousands a day, so section 7's estimate holds. At the cap the backlog takes about five days.

**F3, as D-097 shapes it** (not built yet):
- **Who labels:** an entity's users label faces in their entity's media; our admin and team label everything. analysis checks this too, from the action's role and entity, so a bypassed client check can't widen it.
- **Actions:** link to a person, confirm or reject a possible match, merge groups, move a face out, mark not a face, create a person, seed a person from an account, and erase a person (their faces, crops and links). Every action is kept in `face_actions` with who did it (user id, role, entity), and our team can undo any action.
- **One action code for two ways in:** the CLI, and the portal's actions on a fourth topic in contracts v1.8.0, from the client service, keyed by action id (actor, entity, action, targets, note).
- **Calibration:** public figures first. Their faces come from what is already collected from their own accounts (profile pictures and their own posts), and from openly licensed photos (such as Wikimedia Commons), with each photo's source and licence kept. No scraping of image search engines. "Seed a person from an account" links a person to a monitored account and puts that account's profile-picture faces up as possible matches for a person to confirm. The ~500 labelled pairs come from our team on this seed set first, then from everyday labelling; until then, possible matches only.
- **Erasure:** a person's deletion request removes their face data: crops, vectors, face rows, and links to groups and people. F2 does this for files only the erased subject's media carry; F3 adds the group and person links and the "erase a person" action.

## 15. Built: F3a (unknown groups and possible matches)

F3 is in two parts. **F3a** (this one) gives every stored face its unknown group and, when it looks like a known person, a possible match. **F3b** adds the actions that decide them (section 14).
- **Tables:** `analysis.persons` (a name, an optional tracked entity, the account it was seeded from) and `analysis.face_proposals` (migration 00026). The groups, `analysis.face_groups`, are made at start with `analysis.faces`, since their centres are vectors: a number that is never reused ("Unknown person #N"), a state (`open`, `linked`, `merged`, `not_faces`), the person once linked, the group merged into, the count of faces, the sum of their vectors and the centre (the sum, normalised), and the cover face (the best quality). Each face gains its group, its person, its outcome (`linked`, `possible`, `unknown`, `not_face`), its scores, and whether it is in the search index.
- **The matcher** (the media role, every `analysis.faces.match.every`, 10 seconds; one pod at a time, by an advisory lock) takes the waiting faces, oldest first, `batch` (200) at a time:
  1. **A known person:** the nearest reference face of any person. At `link` (0.50) or more, with `auto_link` on, the face is linked; from `possible` (0.40) a "possible match" proposal waits for a person. `auto_link` is off (the master: possible matches only until about 500 labelled pairs). Reference faces are found in Postgres rather than held in memory (section 4): known people are few, so this costs little, and every pod sees the same ones.
  2. **Its group:** its `neighbours` (10) nearest faces in the search index. It joins a group with two of them at `join` (0.62) or more and an average likeness to all its faces of `join_mean` (0.45) or more, the highest average first; a group of one face, or of copies of one picture, needs `join_one` (0.70); a group with another face of the same picture never qualifies. (Until 26 Dec: 0.45 for all, and the group's centre, which is close to everybody once a group holds many people.) Each other group that qualifies gets a merge proposal. Otherwise it starts a new group. A one-face group out of the index is still found by its centre.
  3. **The group** is updated in the same transaction: its count, sum, centre, cover and last-seen time.
- **The proposals job** (every `propose_every`, 6 hours; one pod at a time) looks at each group changed since its last look:
  - a merge proposal for the groups whose centres are `merge` (0.65) or more alike (the 5 nearest) and whose faces are `join_mean` alike on average, unless one picture has a face in both;
  - for a group not linked, a possible match with the nearest known person's reference face at `possible` or more.
  - Then one-face groups unseen for `single_days` (90) leave the search index. A second face brings the first back.
  - **Nothing is merged or linked by a proposal alone.** One open proposal per pair, and since 25 Dec none again for a pair our team rejected.
  - **Since 25 Dec,** it works in steps of 100 groups, and somebody just named or confirmed is compared with the groups held already within about 10 seconds (the runbook has the details).
- **Erasure:** an erased file's faces leave their groups: each group's count, centre and cover are worked out again from the faces left, and proposals about a group left empty go `stale`. Its number stays.
- **Counts:** `sb_analysis_faces_matched_total{group, person}`, `sb_analysis_face_proposals_total{kind}` and the gauge `sb_analysis_faces_unmatched`.
- **Not yet (F3b):** the actions (link, confirm or reject, merge, move out, not a face, create, seed from an account, erase a person), `face_actions` with who did what, undo, the entity check, the CLI, the reference faces (a confirmed person's best 50), and `faces calibrate`. A face joining a linked group isn't linked to its person until F3b decides how.


## 16. Built: F3b part 1 (the actions)

The actions of section 14, with the CLI of section 5. The portal's actions on a topic come later (F5), through the same code. **Part 2** is `faces calibrate`.
- **Actions:** create a person; define a group as a new person; link and unlink a group; merge two groups; move a face out (to another group or a new one); mark not a face; accept or reject a proposal; seed a person from a monitored account; erase a person. Each one is kept in `analysis.face_actions` (migration 00029) with who took it (id, role, entity), its targets and note. An action ID taken before changes nothing, so the portal's topic can be replayed.
- **Undo, for any action but an erasure:** each action keeps the decisions it changed, before and after. These are a face's group, person and match; a group's state and person; a proposal's state; and whether a person is withdrawn. Undo puts the before back, but only if nothing has changed those rows since; otherwise it names the row, so the later action is undone first. Undoing an undo does the action again. Counts, centres, covers and reference faces follow from the decisions, so they are worked out again rather than kept. A person created by mistake is withdrawn, not deleted (`persons.withdrawn_at`).
- **Decisions I took within the plan (for the master to confirm or change):**
  - **A face joining a group linked to a person** becomes that person's possible match. It is linked only with `auto_link`, which stays off until the calibration.
  - **Merge:** the kept group takes the person either group was linked to. Two groups linked to different people can't be merged until one is unlinked. Accepting a merge proposal puts the smaller group into the larger.
  - **Move:** a face moved into a linked group takes that group's person; moved anywhere else, it is no one's. **Not a face** takes it out of its group and the search for good.
  - **Seed:** only from an account a client monitors. Its profile-picture faces become `seed` proposals (score 0, since they come from the account, not from a likeness) for a person to confirm.
  - **Erase a person:** our team only, with `--yes-delete`. It works as a lifecycle `person:<n>` erasure, and also clears the person's name, seed account and the notes from the kept actions about them. Everyone merged into them goes too (since 25 Dec).
  - **Who:** our admin and team act on everything. An entity's user acts only when every face the action touches is in its entity's media (a file carried by an item whose source the entity monitors, from `client_sources`). They undo only their own actions and can't seed or erase. Linking still sets reference faces used for every entity's media, since known people are shared. *(Changed by the master on 20 Dec: an entity's user's link waits for our team before it sets reference faces; see section 18.)*
  - **Reference faces:** a person's best 50 linked faces by quality, per model, worked out again after every action.
- **With faces off** (production today), the face tables don't exist yet, so the actions refuse and say so.

## 17. Built: F3b part 2 (the calibration)

`sb-analysis faces calibrate` measures the thresholds (possible, link, join, merge, and video_same) on our own faces. It only reads, and changes no setting.
- **Labels come from our team's decisions,** not from a separate labelling tool. Two faces linked to one known person (defined, linked, seeded and confirmed) are the same person. Faces linked to two different people are different people, and a face rejected as a person's possible match is a hard case: it is measured against that person's nearest linked face.
- **Limits:** at most 40 faces per person (the best by quality), so one person with many faces doesn't make most pairs, and at most 5,000 pairs of each kind, picked at random (different people's from a random sample of faces, so a large set stays quick). One model (embedder) at a time.
- **It prints** the error rates at each threshold from 0.20 to 0.80, in steps of 0.025: different people matched (at or above it) and the same person missed (below it), with today's settings marked.
- **It recommends** values only with at least 250 pairs of each kind (the ~500 labelled pairs of section 4): `possible` as the highest threshold that still finds 95% of the same person's pairs, and `link` as the lowest that matches at most 0.1% of different people's pairs. Those targets are my proposal, for the master to confirm or change. Changing the thresholds is a settings change in a release, and `auto_link` stays off until the master decides.
- **Next:** label the seed set of public figures through the actions, run the calibration, and send the master the figures.

## 18. Built: F3b part 3 (entity links, the master's change)

The master confirmed the choices of section 16 except one (20 Dec, 19:25). Known people are shared, so an entity user's mistake would change matches in every other entity's media. So an entity's user's link waits for our team:
- **At once, in its own view:** an entity's user's link (link, define, merge, accepting a possible match, moving a face into a linked group) applies at once and is kept with its entity (`link_entity` on `analysis.faces` and `analysis.face_groups`; NULL means made or confirmed by our team). The master confirmed this plan, items 1 to 4 and 6 to 8, on 20 Dec at 19:38.
- **To our team:** each such link becomes a `confirm_link` proposal: one per group (its link, or its faces linked to its person), and one per face linked apart from its group. Only our team accepts or rejects it.
- **Until confirmed,** its faces are no reference faces, so they match nothing new. A new face joining the group gets no possible match from it, and the calibration doesn't count it. **Once accepted,** it counts like our team's own link.
- **Rejected** (the master, 20 Dec, 19:38): the link stays in that entity's view, marked there "not confirmed by SecureBrand" so the entity knows our team disagrees (`link_rejected`). The rejection is kept in `face_actions` with who made it. The link stays out of reference faces and calibration labels, and isn't proposed again. The team can still unlink it as a separate action.
- **What each viewer sees:** our team sees everything, with unconfirmed links marked by entity. An entity's user sees only faces in its own media (`client_sources`), and another entity's unconfirmed link as no link. A person's page shows only the viewer's own organisation's faces. The portal (F5) uses the same rule (`ShowFaces` with the viewer).
- **A face's proposal touches that face only:** an entity's user decides it even when the face's group also holds other entities' faces. A group-wide action still needs every face of the group in its media.
- **An entity's media, made exact (the master, 21 Dec):** a face is in it only when one of its media belongs to a post or a comment (replies are comments) of one of the entity's sources (the media's `account_id`). Media owned by an account (profile pictures and banners, the entity's own source's included), an audio or a playlist stay with our team. The test is the owner's kind (`MediaReady.owner_kind`, kept in `face_media.owner_kind`), never the role, since a post video's cover is a cover too. Anything else is refused as out of scope.
- **Undo** restores the link's entity. Undoing an entity's link makes its proposal stale, and a link our team confirmed since can't be undone by the entity.

## 19. Built: F4 part 1 (people, groups and proposals published)

Contracts v1.9.0 (tagged 20 Dec, `54ad9e9`) took this note's review: `Face.frame` counts the frames checked, `FaceSkips` has `not_face` and `duplicate`, `Person` has `defined_by_entity_id`, and proposals have their own topic. Part 1 publishes three of the four topics:
- **Topics:** `analysis.persons.v1` (`person:<n>`), `analysis.face_groups.v1` (`fg:<N>`) and `analysis.face_proposals.v1` (`prop:<n>`), compacted, through the outbox. Every record passes the contract's checks in the tests.
- **Every change, once:** triggers on `analysis.persons`, `analysis.face_proposals`, `analysis.face_groups` and `analysis.faces` queue the keys a statement changes (migration 00030's `analysis.face_publish_queue`), so no path is missed: the matcher, an action and its undo, the proposals job, an erasure. A person is queued too when what its record counts changes (a group's link, a face's reference). The job `face-publish` builds each record as it now stands and sends it only when it differs from the last one sent (a hash in `analysis.face_published`), at the next version.
- **Fields worked out:**
  - a person's `reference_faces` (confirmed faces used for matching) and `groups` (linked groups);
  - `defined_by_entity_id`: the entity whose user defined the person (new column `persons.defined_entity`), until any of its links is confirmed by our team;
  - a group's `link_review`: confirmed (our team's), pending or rejected (an entity's, with `link_entity_id`);
  - a group's `media` and `cover_face_id` among published media only; a reader always finds the cover;
  - a merge proposal's direction as accepting does it (the smaller group into the larger);
  - a confirm_link proposal's entity and a seed proposal's account, now kept on the proposal (new columns), a fbs page as `fb:account:<id>`;
  - `decided_at` only when accepted or rejected; `decided_by_action_id` when the deciding action's ID is a UUID (the portal's).
- **Proposals wait until they can be judged** (the master's answer, 20 Dec, 20:10): a proposal goes out only once its face, or every face of its groups, is in a media item announced through the contract, so the team's queue in the portal never shows something it can't look at. A trigger on `analysis.face_media` queues a file's groups and the open proposals about its faces when the file gets a new media item; a proposal decided or stale before then is never sent. Faces in fbs's media appear as fbs moves those media to the contract.
- **Erasure:** an erased person's record and proposals get tombstones.
- **Part 2** publishes `analysis.media_faces.v1` (the faces of each media item, with the frame index) and adds the end-to-end test through Kafka.

## 20. Built: F4 part 2 (media faces published)

The fourth topic, and the test through Kafka:
- **Topic:** `analysis.media_faces.v1` (key: the media ID), compacted, through the outbox, for media items announced through the contract, and since 25 Dec fbs's own with `analysis.media.facebook_results.publish` on (runbook, "Publishing"). Every record passes the contract's checks in the tests.
- **When:** a file without faces at once; a file with faces once the matcher has placed every one of them, so a reader never sees a face without its group. Again, at the next version, when one of its faces is matched, moved, merged with its group, marked not a face, or linked or unlinked (through its group too: the contract asks only for a face's own changes, and the extra records are harmless), and when its job's account or owner changes (an erasure's replacement ID). Its job gone (an erased account's profile pictures and banners): a tombstone.
- **How:** the same queue and job as part 1. The trigger on `analysis.face_media` now also queues the media item when it is linked to its file or unlinked; the trigger on `analysis.faces` queues the file's media items when a face's group, person, match, link or frame changes; a new trigger on `analysis.media_jobs` (made at start with the face tables; migration 00031 removes it on the way down) queues a media item when its job comes for a file already checked, changes or goes.
- **Fields:** the item, account, type and role from its job; frames, faces found, the skips by reason (`not_face` counts the faces marked not a face, which leave the list); each face's box as fractions of the picture (cut at its edges), detection score, quality, group, match and score, and crop key. A face's `person_id` (with `link_entity_id` and `link_review`) only when it is linked apart from its group.
- **Video frames:** `Face.frame` is the frame's 0-based index among the frames the server read (new column `analysis.faces.frame`, kept from now on; faces stored before it read 0, which is still below `frames`), and `frame_ms` its time.
- **End to end:** the faces test now runs the relay too: the matched face's media item and its group come off Redpanda with the contract's headers and pass its checks in production mode.
- **Next:** F5 reads `portal.face_actions.v1` (the portal's actions, with the portal's `person_ref` kept for each person).

## 21. Built: F5 (the portal's face actions)

`portal.face_actions.v1` (contracts v1.9.0) carries what a person does on faces in the portal or the staff console. sb-analysis applies each action through the same engine as the CLI's (section 16), so the rules are the same: who may touch what, the entity's media checked again, an entity user's links put to our team, every applied action kept for undo. The results go out on the face topics (sections 19 and 20). The plan went to the master on 20 Dec, who accepted points 1 to 6 below the same evening (21:35).

**Part 1 (built):**
- **The consumer:** the media role, with faces on, reads the topic in its own consumer group (`analysis.faces.actions`, default `analysis-face-actions`), from the start, committing only what it has applied. Off by default until the master turns it on; the topic exists, with read access for analysis (platform #265).
- **Who:** `STAFF_ADMIN` and `STAFF_TEAM` act as our admin and team; `ORG_ADMIN` and `ORG_MEMBER` as their entity's user (`actor_entity_id`). The actor is kept as `portal:<user ID>`.
- **Actions mapped:** LINK and UNLINK of one group (an unlink must name the group's person); DEFINE of one group, with the portal's `person_ref` kept on the person (new column `analysis.persons.person_ref`, unique, migration 00034); MERGE_GROUPS (the engine now takes several groups into one in a single action, which one undo takes back); MOVE of one face from the group it names (checked) to another group or a new one; NOT_A_FACE (several faces in one action); ACCEPT and REJECT (`prop:<n>`, the reason kept as the note); UNDO.
- **Kept:** applied actions in `analysis.face_actions` under the portal's action ID, so a proposal's `decided_by_action_id` is set; refused ones in `analysis.face_action_refusals` (migration 00034) with who and a reason category (`refused`, `invalid_id`; part 1 also had `not_built`, which part 2 tries again), never the engine's message, which may name a person or an account. Read again, an action kept either way changes nothing.
- **Logs** carry the action ID, the action and the outcome only. Metric `sb_analysis_face_actions_total{action,outcome}`.

**Part 2 (built):** LINK and UNLINK of one face, DEFINE of faces, MOVE from or to a person, MERGE_PERSONS, DEFINE with `seed_account_id`, and UNDO by any user of the same entity, on contracts v1.11.0. `analysis.v1.Person` now carries `person_ref` and `merged_into` (new column `analysis.persons.merged_into`, migration 00035). The CLI takes the same shapes (`link|define --face`, `unlink --face --person`, `move --into-person`, `merge-persons`). The points put to the master, all accepted as proposed:
1. The portal couldn't learn which `person:<n>` its `person_ref` became: `analysis.v1.Person` had no `person_ref`. Proposed: add it (an addition, contracts v1.11.0), and we publish it.
2. MERGE_PERSONS moves every group, face link and open proposal of the person to the target, then withdraws the person (kept; undo puts it back). Proposed: `Person.merged_into` in the same release, so readers can redirect.
3. UNLINK of one face whose group is linked to that person moves the face out into a new unknown group (otherwise the next link of the group would put it back); a face linked apart from its group goes back to its group's person, or to none.
4. MOVE to a person and DEFINE of faces link the faces one by one; they stay in their groups (changed on 26 Dec: made by our team, they leave a group that isn't that person's, into the person's own). An entity user's links become `confirm_link` proposals per face, as now.
5. UNDO: the contract lets an entity's user undo any action of the same entity; the engine allowed only their own. It now follows the contract.
6. DEFINE with `seed_account_id`: define and seed in one action, which one undo takes back.
