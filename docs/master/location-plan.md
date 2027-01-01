# D-101: where accounts and audiences are from — design note

*sb-analysis, 21 December 2026, for the master session. The owner's D-101 (20 Dec, through the master). Contract: v1.12.0 (contracts PR 16), topics `analysis.account_location.v1` and `analysis.audience_mix.v1`, and `content.follow.v1` from tks. Plan agreed by the master on 21 Dec, 00:58 Iraq time.*

> "I want 1, 2, 3, 4, 5, 6 but this should lower ranked since people could post more while traveling, 7 same as 6, 8, (6 to 8 are likely not evidence on their own but supporting), 10, 11, 13" (the owner)

Not wanted: posting hours, and tagged or mentioned people. Everything is off by default, with no AI spend.

## 1. What we publish

- **`AccountLocation`** for an account, keyed by its ID: a country (ISO 3166-1), a subdivision when known (ISO 3166-2, such as `IQ-BG`), a city only from a stated signal, a confidence, and the signals behind it. A signal carries a kind, a country, a count and a weight, and never the text that gave it (no bio, address, phone number or post).
- **`AudienceMix`** for an account whose posts get comments: over 30 days, the shares of its commenters by country and by dialect or language. A value with fewer than 5 commenters goes into "other".
- **The basis** (enforced by the contract's conformance):
  - **stated:** a stated signal gives the country;
  - **estimated:** no stated signal at all, and a network signal gives the country, with supporting signals;
  - **unknown:** otherwise. Supporting signals alone always give unknown.
- **Only known locations are published** (stated or estimated), plus `UNKNOWN` when one we published falls back (the master, 21 Dec). Most commenters stay unknown; publishing them would be millions of empty records.

## 2. The signals

| # | Signal | Contract kind | Class | Where it comes from |
|---|---|---|---|---|
| 1 | YouTube channel country | `STATED_COUNTRY` | stated | `Account.stated_country_code` (yts will fill it), else `stated_country` matched to the country list |
| 2 | Facebook page address | `CONTACT_ADDRESS` | stated | `Account.contact.addresses`, matched to the places and country lists |
| 3 | Flags and place names | `BIO`, `NAME` | stated | the bio, the display name and (since January 2027) the handle, in Arabic, Kurdish and English |
| 4 | Calling codes, country domains | `PHONE_CODE`, `WEB_DOMAIN` | stated | `contact.phones` and phone numbers in the bio and the display name; `links[].domain` |
| 5 | Instagram business city | `STATED_LOCATION` | stated | **not available**: logged-out Instagram shows no location (igs, 21 Dec). `Account.location` is read the same way for any platform that fills it |
| 6 | Places tagged in posts | `PLACE_TAGS` | supporting, lowest | `Post.location` (country, city, name) |
| 7 | Places mentioned | `PLACE_MENTIONS` | supporting, lowest | the place entities in the account's posts and comments |
| 8 | Dialect and language | `DIALECT` | supporting | the local detector (section 4), on every item |
| 10 | Comment network | `COMMENT_NETWORK` | network | where the pages a person comments on are from; for a page, where its commenters are from |
| 11 | Follow network | `FOLLOW_NETWORK` | network | `content.follow.v1` (TikTok) |
| 13 | Audience make-up | — | output | `AudienceMix` |

### Stated signals, the rules

- **Places list** (new, `configs/analysis/places.yaml`, public geography only): Iraq's 18 governorates with their ISO 3166-2 codes, and the main cities and districts under each, with their names and common spellings in Arabic, Kurdish (Sorani and Kurmanji) and English (Hawler, Slemani, Duhok, Halabja under `IQ-SU`). The entity seed's places are folded in.
- **Country list** (new, `configs/analysis/countries.yaml`): every country's ISO code, its Arabic and English names and nationality words, its calling code and its web domain (`.iq`, and the exceptions such as `.uk` for GB).
- **Flags** are worked out from the emoji (two regional-indicator letters, and England's, Scotland's and Wales's flags as GB). Nationality words ("عراقي", "Iraqi") are treated like flags. **In a bio, a country named without a cue counts like a flag too** ("Iraq | Germany" is two flags; "من العراق" or "📍 Germany" is a statement). In a display name, a country's name is a place ("Iraq News").
- **A nationality word beside a thing** ("أكلات عراقية", "امثال شعبية عراقية", "ملابس تركية", "Iraqi street food") says nothing about the account.
- **A country that stands alone in a part of the bio** beats the flags and nationality words of others: "Iraqi | Germany" is an Iraqi in Germany. Two such countries, or Palestine, change nothing.
- **Large cities abroad** (`cities` in the country list: Berlin, Malmö, Dubai, Detroit; about 150 in all) stand for their country after a cue ("Living in Berlin 📍") or alone in a part of the bio, and in an address that names nothing in Iraq. Without one they say nothing: many shops are called after Paris or London.
- **A flag or a nationality word counts only when no other stated signal disagrees, and 🇵🇸 alone never counts.** It is widely used in solidarity (the master, 21 Dec).
- **"Kurdistan" without a city doesn't count alone:** it can be Iraq, Turkey, Iran or Syria.
- **Ambiguous place names need a cue:** a name that is also a common word ("العمارة", "the building"; "الكوت"; "الحلة"; "الرمادي", "grey"), a given name (Soran, Rania, Maysan, Zubair) or a religious reference (Karbala, Najaf, Kufa) counts only next to a cue such as 📍, "من", "في", "ساكن", "based in" or "from", or an attached ب ("بالكوت"), or in an address. So do country names more often used in solidarity or politics than as a home: فلسطين/Palestine, امريكا, اسرائيل/Israel. The lists mark these names. A 📍 at the end of a line is the cue of the name before it. "فرع" (branch), "العنوان", "عنواننا", "branch" and "address" are cues too. For a few cities (Najaf, Karbala, Kufa, Kut, Hillah, Ramadi, Soran, Koya, `trade` in the list) a word of business beside the name is one as well: "جامعة الكوفة", "مطعم النجف", "Kut News".
- **A university, college, institute or airport** beside a town's name gives the governorate only: it may lie outside the town.
- **The added names in a display name or a handle** count only with a cue, a word of business or "حي" beside them: many quarters are parts of people's names.
- **A town beside its governorate's first city** is the more specific one: "كربلاء - الهندية" is in Hindiya.
- **The handle** ("basra.news", "erbil_2024") is read as the display name is. Only whole parts between dots, underscores and dashes count, so "iraqnews" says nothing, and a part that mixes letters and digits is mostly made by the platform ("ali-iq7xz") and says nothing either, except a name of four or more letters with a number behind it ("mosul2020"). A country there counts like a flag ("iraq.news", "shop.iq"): many handles carry the country they write about.
- **Web addresses, e-mail addresses and other accounts' names in a bio** are taken out before places are looked for.
- **Addresses:** the most specific place counts. An address naming several governorates ("our branches: Baghdad, Basra") gives the country only. A quarter whose name is also a common word (Mansour, Yarmouk) gives way to a city named beside it, and says nothing when the address names another country: Riyadh has a Yarmouk too.
- **What doesn't count:** streets, squares and hotels ("شارع فلسطين" in Baghdad, "Baghdad Street", "فندق بابل"; but "بغداد - شارع الربيعي" is Baghdad); a country after "حي" (a Baghdad quarter); a product's origin ("صنع في الصين", "made in Turkey"); "عمان" alone (Oman or Amman); demonyms ("البغدادي", "Al-Basri"), which are family names.
- **Phone numbers** count by their calling code: the contact phones, numbers in the bio and the display name, and WhatsApp links. The number itself is never stored.
  - A full number (with + or 00) says its country. An Iraqi mobile number with 964 in front counts without + too.
  - **An Iraqi landline says its governorate** by its area code (1 Baghdad, 40 Basra, 60 Nineveh, 66 Erbil and 12 more). Diyala's and Babil's codes are left out: no source confirmed them.
  - **A mobile number written the local way** (0770 123 4567) says Iraq only when the account also writes Arabic or Kurdish letters, since British numbers look the same, and then it counts like a flag: any other country the account states wins.
  - **Numbers of several countries** on one account count like flags, and for nothing when one of them can't be told.
  - A shared code gives its main country (+44 the UK), except +1 and +7, which need a valid number to tell the US from Canada, or Russia from Kazakhstan.
- **Web domains:** a country domain counts (`.iq`, `.uk` for GB, `.krd` for Iraq: the Kurdistan Region's own). Generic ones (`.com`, `.net`), country domains used worldwide (`.tv`, `.io`, `.me`), link services (linktr.ee, bit.ly, pin.it), names of one or two letters (rb.gy; except under `.iq`), shops of many countries (amazon.ae) and links to platforms don't.
- **The platform's own country comes before phone numbers and web addresses:** when they say another one, they count like a flag, unless a place the account names says it with them.
- **City** is the places list's standard English name ("Baghdad", "Erbil"), never the account's own text.
- **The signs of January 2027** (the handle, the added names, the new cues, local and 964 numbers, landlines, `.krd`) and the cities abroad are marked as not yet checked. They count like the others; the mark only tells a person's check of 200 accounts which are new (`sb-analysis places`, the runbook's "Account location").
- **The first check** (1 January 2027, 200 accounts): 94 right, 17 wrong, 89 not to be told. The rules above on nationality words beside things, cities abroad, campuses, handles, names in display names, link services, several numbers and the platform's country come from its mistakes. The mended signs get a fresh sample before any older account is read again.
- **Accounts whose records left Kafka** (it keeps them for a week) are read once more from the platform's ClickHouse, by `analysis.location.reread` (off by default).

### Stated signals, the decision

Each stated signal points to a country, and sometimes a subdivision and a city. First weights, to be tuned on what we see:

| Kind | Weight |
|---|---|
| `STATED_COUNTRY`, `CONTACT_ADDRESS`, `STATED_LOCATION` | 1.0 |
| place name in the bio | 0.8 |
| `PHONE_CODE` | 0.8 |
| place name in the display name | 0.7 |
| `WEB_DOMAIN` | 0.6 |
| a flag or nationality word in the bio | 0.6 |
| a mobile number written the local way | 0.6 |
| a flag or nationality word in the name | 0.5 |

- **The country** is the one with the most stated weight, after the flag rules above.
- **The subdivision and the city** come from stated signals for that country, the one with the most weight.
- **Confidence** = 0.95 × min(1, agreeing weight) × agreeing ÷ all stated weight. A channel's own country gives 0.95; a lone flag gives 0.57 in the bio and 0.48 in the name. The signals' `weight` fields are their shares of the stated weight.

## 3. Whom it covers, and the legal point

- **Accounts with their own record** (`content.account.v1`: pages, channels, profiles the collectors read): every stated signal.
- **Every commenter and poster**, whatever the comment sample (D-093): their display name, as the content record carries it, is checked for flags and place names at ingest, before the sample. Most comments are not stored (D-093), so the signal is taken there, and only the signal is kept.
- **The legal point: decided, every record** (the owner, 21 Dec; D-101 point 8 in platform #276). Estimating where private people are from is profiling of personal data. The lawyer approved both options, and the owner chose that every account with a known location, private people included, gets its own `AccountLocation`, and also counts in the `AudienceMix` of the pages it comments on. A setting keeps the narrower option ready:
  - `all` (the default, the owner's choice): an `AccountLocation` for every account with a known location.
  - `public`: an `AccountLocation` only for pages, channels, organisations, verified accounts and monitored accounts. Private people's locations are then used only inside `AudienceMix`, in groups of 5 or more. As built (L1b), this means accounts with a record of their own on `content.account.v1`: the profiles the collectors read.
- **Erasure (D-098):** an erased account's rows go: its location, its signals, its follow links. Both topics get a tombstone. Its comments still count in pages' `AudienceMix` under the replacement ID, with no location kept for it.

## 4. The local dialect and language detector (L2)

Signal 8 must cover every item, not only those the AI reads, with no AI spend.

- **Languages by script and letters:**
  - Sorani Kurdish (`ckb`): Arabic script with ڕ ڵ ۆ ێ ە;
  - Kurmanji (`kmr`): mostly Latin script, with ç ş ê î û;
  - Persian (`fa`): پ چ ژ گ with Persian words;
  - Turkish and English: Latin script and common words;
  - Arabizi: Latin script with the digits 2, 3, 5, 7.
- **Arabic dialects** (iraqi, gulf, levantine, egyptian, msa, other_arabic) by a small character n-gram classifier written in Go: microseconds per item, CPU only.
- **Training data:** items the AI already labelled, so no new spend. They come from the platform's ClickHouse (the master, 21 Dec: November's Postgres history is gone), read with analysis's own login `analysis_ro`: the latest analysis of each post or comment (`item_analysis`, audits left out), then the item's text (`comments`, `posts`). A share is held out to report accuracy per dialect. **Accuracy is measured against the AI's labels, not against people:** it says how often the detector agrees with the AI. The training run is a command in a release, run as a Kubernetes Job from a reviewed change, never by hand (the master approved it, 21 Dec). It reads only, logs counts only, and keeps the model in our database, never in git (the repository is public).
- **Built as (L2a, 21 Dec):** `internal/dialect` (the rules and the classifier: multinomial naive Bayes over 1- to 4-letter n-grams of the folded Arabic text, hashed into 2^22 buckets, a bucket kept when seen in at least 5 texts, then calibrated); `sb-analysis dialect train` (`internal/dialecttrain`), the chart's `dialectTrain` Job (off) and `analysis.dialect_models` (migration 00040). How it runs: the runbook's "Dialect detector (D-101 L2)". L2b then labels every comment at ingest with the kept model.
- **Built as (L2b, 21 Dec):** at ingest, every comment record's text gets a label (`analysis.dialect`, off by default), kept as a number on its comment network row, never the text. The model is chosen by ID through a reviewed change; 0 labels languages by their letters, Arabic as `ar`. The audience mix's languages then come from all comments: the detector's most common value, the AI's dialect winning over a plain `ar`. Labels roll into monthly counts per commenter with the rows (migration 00041). How it runs: the runbook's "Labels at ingest (L2b)".
- **Not embeddings:** embedding millions of comments a day with bge-m3 on CPU is too heavy.
- **Per account,** the counts of items in each dialect or language, kept by day: the account's main one gives the `DIALECT` signal when it points to one country: iraqi to IQ, egyptian to EG. Gulf, levantine, Kurdish and the rest span several countries, so they give no country signal (they still count in `AudienceMix`). It is supporting only.

## 5. Networks and audience (L4 to L6)

- **Comment edges:** at ingest, for every comment record (stored or not), +1 to (day, the page or account that owns the post, the commenter). Accounts get a number (a `bigint` map) to keep rows small. Kept by day for 30 days, then rolled into monthly totals (nothing is thrown away; the owner's "keep all data").
- **No circles:** network evidence comes only from accounts with a **stated** location. Otherwise pages placed by their commenters, placed by the same pages, would confirm each other.
- **A person (estimated):** the pages they commented on in 30 days that have a stated location. At least 3 such pages, and one country with at least 60% of them. Confidence grows with the number of pages and the top share; supporting signals that agree add a little.
- **A page (estimated):** its commenters with a stated location. At least 10, and one country with at least 60%.
- **Follow network (L6):** a link means "was on the list when observed" (tks reads lists incrementally and never sees departures; the master, 21 Dec). Recent links weigh more. The same thresholds as comments.
- **Built as (L5a, 21 Dec):** one row per comment rather than +1 per (day, page, commenter), so a comment read again counts once; its key is a 64-bit hash of the comment's ID. Rows are kept 35 days (`analysis.audience.keep_days`), then rolled into monthly totals per (month, page, commenter); a comment published before that isn't counted. About 118 bytes a comment with its indexes (measured): about 11 GB at today's 2.7 million a day, 35 GB at the worst day seen.
- **Built as (L5b, 21 Dec):** from 30 minutes past each Iraq midnight, for each account whose posts had comments in the 30 days before; a run goes 500 accounts a transaction and carries on after a restart. A commenter's main language is the one most of their comments the AI read in the window are in, on any page (`ar` when too short to tell the dialect). Only changed records go out; an account with no comments in the window is withdrawn, an erased one at once.
- **Order changed (the master, 21 Dec):** the audience mix comes before L2 to L4. Until L2, a commenter's language comes from the comments the AI read (the AI budget is $0.01 a day, so few at first; `commenters_with_language` says how many). L2 comes right after L5.
- **AudienceMix (L5):** each day, for each account with comments in the last 30 days: comments and distinct commenters; commenters by country (from their `AccountLocation`, stated or estimated) and by their main language in the window. **A commenter counts in a page's mix only if their location holds without that page** (leave-one-out), or every page's audience would look like its own country.

## 6. Size

- **The worst day seen:** 8.5 million comments (CLIENT-REQ-081, November). The ingest-time work is string checks and the small classifier: well under a CPU core at that rate.
- **Comment edges at that rate, kept for 35 days:** about 300 million rows of 4 numbers, about 35 GB with their indexes (118 bytes a row, measured for L5a); about 11 GB at today's usual 2.7 million a day. The monthly totals add one row per month, page and commenter. The master confirmed the new server has room and that no measurement is needed first (21 Dec).
- **Locations:** one row per account with a signal or a record of its own, a small share of all accounts.
- **Outbox:** only changes are published, as for the face topics.

## 7. The PRs

| PR | What | State |
|---|---|---|
| L0 | This note | merged (#113) |
| L1a | The stated parser and decision (`internal/location`): the places and country lists, flags, phone codes, web domains, addresses; unit tests, nothing wired | merged (#114) |
| L1b | `AccountLocation` (stated or unknown): the account records, names at ingest, tables, the publish job, erasure, the `all`/`public` setting (default `all`); off by default. How it runs: the runbook's "Account location (D-101)" | merged (#115), on since 21 Dec |
| L2a | The local dialect detector: the rules and classifier, the training command (from ClickHouse), the model in the database, the chart's Job; off by default. How it runs: the runbook's "Dialect detector (D-101 L2)" | merged (#120) |
| L2b | Every comment labelled at ingest with the kept model; commenters' languages from all their comments; off by default. How it runs: the runbook's "Labels at ingest (L2b)" | merged (#122) |
| L3 | Supporting signals: place tags, place mentions, dialect per account | |
| L4 | Comment network and the estimated basis | |
| L5a | The comment network (moved ahead of L4, the master, 21 Dec): one row per comment, monthly totals, erasure, size metrics; off by default. How it runs: the runbook's "Comment network (D-101 L5a)" | merged (#117) |
| L5b | `AudienceMix`, daily, from the network: countries from stated locations (estimated ones join with L4, and leave-one-out with them); languages from what the AI read until L2; off by default. How it runs: the runbook's "Audience mix (D-101 L5b)" | merged (#118) |
| L6 | Follow network, once tks publishes | |

**Needs from the platform:** the two topics and `content.follow.v1` exist (platform #276; the `analysis.` prefix ACL gives Write, `content.` gives Read); still needed: the counts-only measurement of distinct commenters once collection resumes; yts filling `stated_country_code`; tks publishing `content.follow.v1`, with its cadence and list lengths.
