# D-109: screenshots, news cards and QR codes — design note

*sb-analysis, 22 December 2026, for the master session. The owner's D-109 (22 Dec, through the master). Everything stays off by default, and with it off the AI is asked exactly what it is asked today.*

**The master's answers (22 December, 13:18 Iraq time):**
- **Accepted.** QR codes are built first, then screenshots and cards together, once the contract v1.14.0 is tagged.
- **`SourceCheck` waits** for a version of its own, just before the comparison is built.
- **Coverage per page:** igs and tks publish it, without the window, so completed jobs and the time between them count. yts and fbs don't publish it per page yet, so on Facebook and YouTube the result is "found" or "can't tell" for now.
- **Links and phone numbers are matched in the client's service,** over the platform's tables. sb-analysis only publishes the domain and the number.
- **`text_in_image` isn't masked:** the owner decided on 14 November that texts are shown in full. Only the new fields stay free of personal numbers.
- **A person looks** at every "not found" and "similar" before a client sees it.

## 1. In short

| Part | How | Extra AI call | Extra cost per 1,000 images |
|---|---|---|---|
| **Customer screenshots** | one more field in today's image answer | none | with news cards: about $0.04, at most $0.13 (section 6) |
| **News and quote cards** | one more field in today's image answer | none | in the line above |
| **Is the card on the page it names?** | our own comparison with the posts we hold | none | $0 |
| **QR codes** | an open library in the media worker | none | $0, about 50 ms of processor time per image |

Two things decide how good the second step can be, and neither is in our hands yet: **knowing which accounts belong to an outlet**, and **knowing when we really read them** (section 4).

## 2. Customer screenshots

**Built (22 December), off by default,** together with section 3: `analysis.media.screenshots` and `analysis.media.news_cards`, see the [runbook](../runbooks/analysis.md#customer-screenshots-and-news-cards-d-109). What I added while building:
- **A good speed test is included too,** not only a slow one: the image's sentiment tells them apart.
- **An amount of nine digits or more without a separator is dropped:** it is an account's or a transfer's number.
- **A card whose headline isn't in the image's text is dropped** (fewer than half of its words). A translated or shortened headline would later look like "not found".
- **A printed date needs its day and year in the image's text,** so a missing year isn't filled in.
- **Not on profile pictures, banners and thumbnails.**

**Field:** `MediaAnalysis.screenshot`, at most one per image or video.
- **Kind:** speed test, no signal, app error, failed payment, support chat.
- **About whom:** the company or app, linked to our registry when known.
- **Values:** download and upload speed (Mbps), ping (ms), the amount and currency of a failed payment, the error's code or words.
- **Confidence,** 0 to 1.

**Checks without AI, before storing:**
- A number that isn't also in the text read from the image is dropped. The AI then can't invent a speed.
- Speeds outside 0–10,000 Mbps and unreadable units are dropped.
- **Personal data never goes in:** the AI is told not to copy names, phone, card, account or transfer numbers, and the error text goes through the same masking as other text, plus long digit runs.

**A question on today's data:** receipts and support chats show names and numbers, and `text_in_image` already carries what is written in an image, as it is. I propose to mask phones, e-mails and long digit runs there for `failed_payment` and `support_chat`. It changes a field others read, so it needs your yes.

## 3. News and quote cards: what the AI says

**Field:** `MediaAnalysis.news_card`, at most one.
- **Kind:** news or quote.
- **The page it claims:** the name on the card, linked to our registry when known. It means "this name is on the card", never "this outlet made it".
- **The headline or the quoted words,** as written, up to 300 characters.
- **The speaker,** only a public person. Otherwise empty.
- **The date printed on it,** only when complete.
- **Confidence.**

The AI is told **not to judge whether the card is real**.

## 4. News and quote cards: the comparison

A separate step without AI, and a separate record (`analysis.source_check.v1`, keyed by the media ID), because the answer comes later than the image's analysis and can change.

**Results:**

| Result | When |
|---|---|
| **Found** | a post of that outlet carries the headline, with the same numbers. The record names the post, and says whether it is still on the page |
| **Not found** | we read the page completely over the whole window, and nothing in it is close |
| **Can't tell** | with the reason: the outlet isn't known to us; we don't collect it; we had a gap; the headline is too short; a similar post exists but its words or numbers differ |

**How it compares:**
1. **Which accounts:** a list of outlets and their accounts, proposed from names and handles and **confirmed by our team**. Without a confirmed account the result is "can't tell". A page with a look-alike name would otherwise count as the outlet.
2. **Which posts:** three days either side of the printed date. Without a date, from seven days before the image was posted to one day after.
3. **What is compared:** the post's text, the text in its images, and the words of its videos, after our Arabic normalisation. Found needs at least 85% of the headline's words in the same order **and** every number equal. From 50% to 85%, or with a different number, it is "similar". These limits are my starting values; without labelled data they are tuned on made-up examples and a look by our team.
4. **When:** "found" at once. "Not found" at the earliest 24 hours after the image was posted, and only after a complete read of the page. The check is repeated for 7 days, so a post that reaches us late turns "not found" into "found".

**"Similar" matters most to a client:** an outlet's real card with a changed number or name. It stays under "can't tell", with the similar post beside it, so a person looks.

**Deleted posts:**
- **We had it, and the page removed it later:** we keep the text, so the result is "found", with `post_visible` false. We only learn of a removal when the collector reads the post again.
- **Removed before we ever read it:** we can't know. So "not found" is never given across a gap. It carries the window, the number of posts compared and the longest time between two reads. If that is over 6 hours, the result is "can't tell".
- **Published elsewhere:** the outlet's website, Telegram and stories aren't collected. The record lists the accounts it looked at.

**Wording for the portal:** "Not on the pages of `<outlet>` that we read between `<date>` and `<date>`. The post may have been deleted, or published where we don't look." Never "fake".

**What it needs from outside:** `collection.coverage.v1` with the account, its window and its status for every read of a page. I don't read that topic yet. **Do the collectors publish it for each page?** If not, every result except "found" is "can't tell".

**For the owner's lawyer before clients see it:** showing "not found" next to the name of the person or page that posted the card can damage them if we are wrong. I flag it and don't decide it.

## 5. QR codes

**Built (22 December), off by default:** `analysis.media.qr`, see the [runbook](../runbooks/analysis.md#qr-codes-d-109). What changed while building:
- **A payment code between two people keeps nothing.** It names a person, not a shop, and says so by having no business category. A shop whose code has none is treated the same.
- **Light codes on a dark ground are read too.**
- **The reader stops itself** after 5 seconds, or at more than 300 corner marks in a picture. Without that, a picture filled with corner marks kept the library busy for over 12 seconds, where I stopped waiting.
- **It is faster than measured below:** about 20 ms for 1080 × 1350 without a code, 0.14 s for 12 megapixels.

**Field:** `MediaAnalysis.qr_codes`.

| Kind | What is stored |
|---|---|
| Link | the address and its domain. A WhatsApp or telephone link also gives the phone number |
| Phone | the number in international form. From a contact card: the number only, no name |
| Payment | the shop's name and number from the standard payment code; not the whole code |
| Wi-Fi | the network's name. **The password is removed before anything is stored or logged** |
| Other | the text, up to 300 characters |

**Never stored:** two-factor login secrets (`otpauth:`). The code is counted, its content is left out (`content_withheld`).

**Links are never opened,** so a short link stays short and we don't know where it leads.

**Measured today** with an open Go library (gozxing 0.1.1) on made-up busy images of 1080 × 1350 with one straight, clean code:

| Longest side read | Smallest code read (its width in the original) | Time |
|---|---|---|
| 1350 (the original) | 100 pixels, the smallest tried | about 50 ms |
| 1024 (what the AI gets) | 130 pixels | about 30 ms |
| 512 (today's video frames) | 250 pixels | about 10 ms |

- **Images are read before they are made smaller.** A 12-megapixel photo without a code took 0.34 s.
- **Video frames at 512 are too small** for many codes, so with QR on, ffmpeg also writes the same frames at 1,280 for the reader. The AI still gets 512. A code shown only between two of the 8 frames is missed.
- Real photos (tilted, blurred, with a logo in the middle) will do worse. That isn't measured.
- A code is read with its own error correction, so it has no confidence: it is read or it isn't.

**The matching with links and phone numbers in texts:** I publish the domain and the phone number in a standard form for it. **I found no such matching here or in the platform repository. Where should it run?**

## 6. The extra cost

No paid call was made. Haiku's prices are $0.10 a million tokens in, $0.01 from the cache and $0.50 out; today's image costs about $0.21 per 1,000.

| | Low | High |
|---|---|---|
| Instructions, about 1,150 characters (1,349 as built) | 290 tokens, from the cache | 660 tokens, not cached |
| Answer format, about 900 characters | 225 tokens | 515 tokens |
| Answer: two empty fields on every image, filled ones on about 13% (a guess) | 24 tokens | 24 tokens |
| **Per 1,000 images** | **about $0.04** | **about $0.13** |

A video has one answer for all its frames, so it costs the same as one image. If every image were a news card, the answers would add about $0.06 more. The first day's real token counts will replace this table.

## 7. The contract (additions only, for v1.14.0)

```proto
// In MediaAnalysis:
  // A customer's problem shown in the image. Unset when there is none, or
  // when the analysis is off. Since v1.14.0.
  CustomerScreenshot screenshot = 28;
  // A designed news or quote card. Unset when it isn't one. Since v1.14.0.
  NewsCard news_card = 29;
  // QR codes read in the image or the video's frames, each content once.
  // Since v1.14.0.
  repeated QrCode qr_codes = 30;

message CustomerScreenshot {
  ScreenshotKind kind = 1;
  // The company or app it is about: the registry's ID (empty when unlinked)
  // and its name, or the words on the image.
  string entity_id = 2;
  string entity_name = 3;
  // Readable values. Unset when not readable, never guessed.
  optional double download_mbps = 4;
  optional double upload_mbps = 5;
  optional double ping_ms = 6;
  optional double amount = 7;
  // ISO 4217.
  string currency = 8;
  // The error's code or words, contact details and long numbers masked.
  string error_text = 9;
  // 0 to 1.
  float confidence = 10;
}

enum ScreenshotKind {
  SCREENSHOT_KIND_UNSPECIFIED = 0;
  SCREENSHOT_KIND_SPEED_TEST = 1;
  SCREENSHOT_KIND_NO_SIGNAL = 2;
  SCREENSHOT_KIND_APP_ERROR = 3;
  SCREENSHOT_KIND_FAILED_PAYMENT = 4;
  SCREENSHOT_KIND_SUPPORT_CHAT = 5;
}

message NewsCard {
  NewsCardKind kind = 1;
  // The outlet or official page whose name is on the card. It doesn't say
  // that it published the card.
  string claimed_entity_id = 2;
  string claimed_name = 3;
  // The headline, or the quoted words, as written.
  string headline = 4;
  // The public person quoted; empty otherwise.
  string speaker_entity_id = 5;
  string speaker_name = 6;
  // The date printed on the card, YYYY-MM-DD; empty when missing or partial.
  string printed_date = 7;
  float confidence = 8;
}

enum NewsCardKind {
  NEWS_CARD_KIND_UNSPECIFIED = 0;
  NEWS_CARD_KIND_NEWS = 1;
  NEWS_CARD_KIND_QUOTE = 2;
}

message QrCode {
  QrKind kind = 1;
  // The link, the network's name, the shop's name, or the text. Never a
  // Wi-Fi password or a login secret.
  string content = 2;
  // The registrable domain of a link.
  string domain = 3;
  // E.164, from a phone code, a contact card, or a telephone or WhatsApp link.
  string phone = 4;
  // A payment code's merchant number.
  string merchant_id = 5;
  // Something was read that we don't store.
  bool content_withheld = 6;
  // In a video: the first frame it is in, in milliseconds.
  int64 frame_ms = 7;
}

enum QrKind {
  QR_KIND_UNSPECIFIED = 0;
  QR_KIND_LINK = 1;
  QR_KIND_PHONE = 2;
  QR_KIND_PAYMENT = 3;
  QR_KIND_WIFI = 4;
  QR_KIND_OTHER = 5;
}

// SourceCheck says whether a news card is among the posts we hold from the
// page it names (new compacted topic analysis.source_check.v1, key: the
// media ID). The latest record replaces the earlier ones; a tombstone
// follows the media item's erasure. NOT_FOUND never means that the card is
// false: the post may be deleted, or published where we don't look.
message SourceCheck {
  string event_id = 1;
  string media_id = 2;
  string owner_id = 3;
  string platform = 4;
  SourceCheckResult result = 5;
  // Why it can't be told; unset for the other results.
  SourceCheckReason reason = 6;
  // The outlet, and its accounts whose posts were compared.
  string claimed_entity_id = 7;
  repeated string account_ids = 8;
  // The post found, or the similar one, and how much of the headline is in
  // it (0 to 1).
  string post_id = 9;
  float match_score = 10;
  // Whether that post was still on the page when last read.
  optional bool post_visible = 11;
  // What was looked at.
  google.protobuf.Timestamp window_from = 12;
  google.protobuf.Timestamp window_to = 13;
  int32 posts_compared = 14;
  // The longest time between two complete reads of the page in the window.
  int64 longest_gap_seconds = 15;
  google.protobuf.Timestamp checked_at = 16;
  // No further check is planned.
  bool final = 17;
}

enum SourceCheckResult {
  SOURCE_CHECK_RESULT_UNSPECIFIED = 0;
  SOURCE_CHECK_RESULT_FOUND = 1;
  SOURCE_CHECK_RESULT_NOT_FOUND = 2;
  SOURCE_CHECK_RESULT_CANNOT_TELL = 3;
}

enum SourceCheckReason {
  SOURCE_CHECK_REASON_UNSPECIFIED = 0;
  SOURCE_CHECK_REASON_OUTLET_UNKNOWN = 1;
  SOURCE_CHECK_REASON_NOT_COLLECTED = 2;
  SOURCE_CHECK_REASON_COLLECTION_GAP = 3;
  SOURCE_CHECK_REASON_HEADLINE_TOO_SHORT = 4;
  SOURCE_CHECK_REASON_SIMILAR_POST = 5;
}
```

**Conformance:** a screenshot and a card have a kind and a confidence from 0 to 1; a phone is E.164; a Wi-Fi code has no password in its content; `NOT_FOUND` has a window, accounts and at least one complete read; a reason exactly with `CANNOT_TELL`; a post ID with `FOUND` and `SIMILAR_POST`.

## 8. What I would leave out

- Any opinion of the AI on whether a card is real.
- Opening or expanding links.
- More than one screenshot or card per image.
- From screenshots: the test server, IP address, phone model and app version; anything that names a person.
- QR codes in profile pictures and thumbnails, and other barcodes.
- "Not found" as an alert or in any count that clients see, until our team has looked at a first set.

## 9. Without labelled data (D-108)

- Each AI field carries its confidence, and the portal should show it.
- **I agree that our team looks first.** I'd go further for "not found" and "similar": those always need a person before a client sees them, not only while they are new.
- QR codes don't need it: they are read exactly, or not at all.

## 10. Erasure

An erasure of the item's author clears the three fields and removes the check (a tombstone), like the image's other personal data today. An erased outlet account leaves the comparison.

## 11. Order of building, after your review

1. The contract.
2. QR codes: no AI, and the least that can go wrong.
3. Screenshots and cards together, so that the image instructions change once.
4. The comparison, once the outlets' accounts and the coverage records exist.

Each has its own switch, off by default.
