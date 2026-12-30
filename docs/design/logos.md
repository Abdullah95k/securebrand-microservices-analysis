# Logos and emblems: finding them in pictures and videos

*30 December 2026. Asked for by the owner on 30 December: a logo finder for all media, built the way the faces are. **So far only its test exists, and it is off.** What follows the test is written down here as a plan.*

## What it is for

1. **Find** the places in a picture or a video's frame that hold a logo or an emblem.
2. **Turn each into a fingerprint** (256 numbers) and put equal ones together: "Unknown logo #12".
3. **A person names a group once.** From then on the logo is recognised everywhere, and it is tied to the brand, party or ministry in our registry.

All of it runs on our own server. No picture leaves it and it costs no AI money. The paid reading of a picture already names some logos; this doesn't replace it.

## The models

| Step | Model | Licence | Size |
|---|---|---|---|
| Find the places | OWLv2 base, Google, asked for words such as "logo" | Apache 2.0 | 111 MB (8-bit) |
| Fingerprint | SigLIP 2 base 224, Google | Apache 2.0 | 372 MB |
| Tell logos apart better | a small table of our own (`deploy/logos/table.npz`) | ours | 0.4 MB |

- **The two files** are ONNX versions that others made of Google's models. They hold numbers only, no code, and are pinned to a commit and their SHA-256 in the [Dockerfile](../../deploy/docker/Dockerfile).
- **Our own table** was learned from 600 logos of a free collection (CC0) and 60 made-up Arabic ones, placed on free photos. Nothing of ours went into it, no answer of a paid AI, no face.
- **For the owner's lawyer:** both models were trained by Google on pictures from the web. That is said in their descriptions and isn't ours to judge.
- **Looked at and left out:** models with a licence that forbids business use, models that need their makers' code, and models offered only as pickle files.

## The first test: free and made-up pictures

29 and 30 December, in a test container. Logos were placed on free photos, at 2 to 30 % of the picture's size, turned, faded and compressed. 118 real photos had none of the logos we knew.

| Question | Result |
|---|---|
| Is the logo's place found? | 82 % with 2 wrong places a picture, 93 % with 4 |
| Is a logo that was shown once recognised? | 63 % get the right name, 1 wrong name in 160 pictures, none on the 118 real photos |
| Do unknown logos come together? | 41 % of the pairs. Of 182 groups 78 held one logo, 12 several, 92 were things of the photos |

- **The strength:** a wrong name is rare. **The weakness:** half of the groups are no logos, so a person has to be able to say "not a logo", and small or faded ones are missed.
- Placed logos aren't real ones. What counts is the test on our own pictures.

## The test on our own pictures

At most 500 stored pictures and video frames, on our own server, looked at by a person afterwards. How to run it: the [runbook](../runbooks/analysis.md#the-logo-finders-test).

- **The pictures:** up to 50 of each platform at random, and up to 7 pages of each with 10 pictures, because a page's own logo should come back in many of them. Only posts' pictures and videos: no comment's picture, no profile picture.
- **The person** says for up to 70 pictures which places are logos and how many were missed, and for up to 30 groups whether they are one logo. About 30 minutes, on a phone or a computer.
- **What it answers:** how many logos are found and how many places are wrong at each strictness; how many groups are one logo; whether the paid reading saw logos that this doesn't; how long a picture takes.
- **What it takes:** 15 to 18 seconds of one processor for a picture and 0.3 for each place, 2.1 GB of memory at the fullest. 480 pictures with two processors: 1.5 to 2 hours.

**When is it good enough?** Decided with the platform before anything is built on it. My proposal: at least 7 in 10 logos found with at most 3 wrong places a picture, and at least 8 in 10 of the groups that a person calls logos hold one logo only.

## If the test is good

Each step off until the platform releases it.

1. **All day:** one processor at first, behind faces and speech. At most 4 frames of a video, none like the one before. More only after a measured day.
2. **Groups and naming** as with faces: the numbers of unknown logos, naming one, putting two together, taking one out, "not a logo", undo.
3. **Taught from what we see:** a page's own posts show its logo in many sizes. No upload at first.
4. **Results** on topics of their own. The contract is written by the platform after the test: per file the logos with their place, how sure each is and whose it is.
5. **A brand in the registry** is named by its entity ID. Where there is none yet, one is defined with a name, as for people.
