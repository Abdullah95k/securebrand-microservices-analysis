"""sb-analysis's small comment classifier (the owner's D-172): the mood of a
comment, and whether it insults, is sarcastic or is hate speech, from one
small model of our own.

It trains when it starts: an open Arabic model (CAMeLBERT, Apache 2.0) learns
all of it at once from public comments marked by people (TASKS: each with its
licence). It never learns from a part of each, and says how many of those it
gets right. No text of ours and no answer of another model is used for that.

  POST /v1/classify   {"texts": ["...", "..."]}
  GET  /healthz       200 once it can answer
  GET  /v1/sets       the public comments it learns from and those it leaves
                      out, so that another way of reading can be measured on
                      the same ones ("sb-analysis marks vectors")

The answer is the one internal/eval's Classifier reads: one item per text, in
order, {"sentiment": {"label": "negative", "score": 0.93}, "toxicity": ...}.

No text is stored, and nothing about one is logged.
"""

import csv
import hashlib
import json
import math
import os
import random
import re
import signal
import sys
import threading
import time
import zipfile
from dataclasses import dataclass
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from xml.etree import ElementTree

import numpy as np

MAX_BYTES = 8 << 20
MAX_TEXTS = 2000
MAX_TOKENS = 72
MAX_WITH_POST = 200  # a comment and its post: the longer of them is cut
SHORTEST, LONGEST = 4, 499  # letters of a comment it learns from
TOO_CLOSE = 0.5
SEED = 1
# How it learns (the platform's recipe of 1 January 2027, tried there on five
# answers at once): each batch asks for one answer only, and the batches of
# all are mixed. The new last steps learn faster than the model under them.
ROUNDS, BATCH = 2, 32
RATE, HEAD_RATE, DECAY, WARM_UP, LAST_RATE, DROP = 3e-5, 3e-4, 0.01, 60, 0.02, 0.1
RARE = 0.7  # how much more a rare label counts: 0 not at all, 1 as if it were as frequent


@dataclass
class Source:
    """A public file of marked comments: its columns (a workbook's letters, a
    table's names) and what its marks mean. leave_out: how many comments of
    each label are never learnt from. lowest: how many of 100 must be right of
    those, the average of the labels, or the server doesn't open."""

    file: str
    text: str
    mark: str
    labels: dict  # mark: label
    leave_out: dict  # label: comments
    lowest: float = 0


@dataclass
class Task:
    """Something to learn: its labels, and the files that teach it."""

    labels: list
    sources: list


# The names and labels are internal/eval's Heads. Each file states a licence
# that allows this use (docs/runbooks/analysis.md, "A small model of our own").
TASKS = {
    # 14,000 comments in Iraqi Arabic.
    "sentiment": Task(["positive", "negative", "neutral"], [
        Source("IRAQIDSAD.xlsx", "A", "B", {"0": "positive", "1": "negative", "2": "neutral"}, {"positive": 1000, "negative": 1000, "neutral": 1000}, 86)]),
    # 4,000 comments on Arabic news posts and 8,200 Egyptian texts. Neither
    # says how bad an insult is: every one is the milder label.
    "toxicity": Task(["none", "mild"], [
        Source("MPOLD.xlsx", "C", "D", {"Non-Offensive": "none", "Offensive": "mild"}, {"none": 665, "mild": 135}, 79),
        Source("EGYPTIAN.csv", "text", "label", {"Neutral": "none", "Offensive": "mild"}, {"none": 300, "mild": 200}, 92)]),
    # The same two: what attacks a people, a faith or women.
    "hate": Task(["no", "yes"], [
        Source("MPOLD.xlsx", "C", "H", {"-": "no", "V": "no", "HS": "yes"}, {"no": 740, "yes": 60}, 60),
        Source("EGYPTIAN.csv", "text", "label", {"Neutral": "no", "Offensive": "no", "Sexism": "yes", "Racism": "yes", "Religious Discrimination": "yes"},
               {"no": 400, "yes": 400}, 92)]),
    # 15,500 tweets, most in Modern Standard Arabic, and 3,100 texts whose own
    # writers say whether they meant it.
    "sarcasm": Task(["no", "yes"], [
        Source("ArSarcasm-v2-training.csv", "tweet", "sarcasm", {"FALSE": "no", "TRUE": "yes"}, {"no": 1200, "yes": 300}, 72),
        Source("ArSarcasm-v2-testing.csv", "tweet", "sarcasm", {"FALSE": "no", "TRUE": "yes"}, {}),
        Source("iSarcasmEval.csv", "text", "sarcastic", {"0": "no", "1": "yes"}, {"no": 300, "yes": 100}, 72)]),
}


def say(msg):
    print("classify:", msg, flush=True)


# --- the marked comments ---


def rows(path, *columns):
    """Columns of a workbook's first sheet. Read by hand: a library for it
    would be one more thing to trust."""
    ns = {"m": "http://schemas.openxmlformats.org/spreadsheetml/2006/main"}
    text = "{%s}t" % ns["m"]
    with zipfile.ZipFile(path) as z:
        shared = []
        if "xl/sharedStrings.xml" in z.namelist():
            for si in ElementTree.fromstring(z.read("xl/sharedStrings.xml")).findall("m:si", ns):
                shared.append("".join(t.text or "" for t in si.iter(text)))
        sheet = ElementTree.fromstring(z.read("xl/worksheets/sheet1.xml"))
    for row in sheet.iterfind("m:sheetData/m:row", ns):
        got = {}
        for c in row.findall("m:c", ns):
            col = re.match(r"[A-Z]+", c.get("r", "")).group()
            v = c.find("m:v", ns)
            if c.get("t") == "s" and v is not None:
                got[col] = shared[int(v.text)]
            elif c.get("t") == "inlineStr":
                got[col] = "".join(t.text or "" for t in c.iter(text))
            elif v is not None:
                got[col] = v.text
        yield [got.get(c, "") for c in columns]


def table(path, *columns):
    """Columns of a table with their names in its first line."""
    with open(path, encoding="utf-8", newline="") as f:
        for row in csv.DictReader(f):
            yield [row[c] or "" for c in columns]


def marked(folder, task):
    """The comments with one mark: (text, the label's place, the source's).
    Texts that people marked in two ways are left out."""
    marks, source = {}, {}
    for i, src in enumerate(task.sources):
        read = table if src.file.endswith(".csv") else rows
        for text, mark in read(os.path.join(folder, src.file), src.text, src.mark):
            text, mark = " ".join(text.split()), re.sub(r"\.0+$", "", mark.strip())
            if mark in src.labels and SHORTEST <= len(text) <= LONGEST:  # the heading isn't
                marks.setdefault(text, set()).add(task.labels.index(src.labels[mark]))
                source.setdefault(text, i)
    return [(t, next(iter(m)), source[t]) for t, m in marks.items() if len(m) == 1]


def close_to(tests, others, limit):
    """Which of the others say nearly the same as one of the tests: the cosine
    of their pieces of 3 and 4 letters, weighted by how rare these are."""
    index, docs = {}, []
    for text in tests + others:
        seen = {}
        for n in (3, 4):
            for i in range(len(text) - n + 1):
                g = index.setdefault(text[i : i + n], len(index))
                seen[g] = seen.get(g, 0) + 1
        docs.append(seen)
    df = np.zeros(len(index))
    for d in docs:
        df[list(d)] += 1
    idf = np.log((1 + len(docs)) / (1 + df)) + 1
    where = [[] for _ in index]  # piece: the others that hold it
    for j, d in enumerate(docs[len(tests) :]):
        norm = math.sqrt(sum((c * idf[g]) ** 2 for g, c in d.items())) or 1
        for g, c in d.items():
            where[g].append((j, c * idf[g] / norm))
    where = [(np.array([j for j, _ in w], int), np.array([v for _, v in w])) for w in where]
    near = np.zeros(len(others), bool)
    for d in docs[: len(tests)]:
        norm = math.sqrt(sum((c * idf[g]) ** 2 for g, c in d.items())) or 1
        score = np.zeros(len(others))
        for g, c in d.items():
            at, v = where[g]
            score[at] += v * (c * idf[g] / norm)
        near |= score >= limit
    return near


def split(data, task):
    """For each source a test part with so many of each label, and the
    comments to learn from, which say something else than every one of them.
    Chance goes by the text itself, so two answers that one file teaches leave
    out mostly the same of its comments."""
    data = sorted(data, key=lambda x: hashlib.sha256(f"{SEED} {x[0]}".encode()).digest())
    tests, rest = [[] for _ in task.sources], []
    room = [dict(src.leave_out) for src in task.sources]
    for t, m, i in data:
        if room[i].get(task.labels[m], 0) > 0:
            room[i][task.labels[m]] -= 1
            tests[i].append((t, m))
        else:
            rest.append((t, m))
    near = close_to([t for test in tests for t, _ in test], [t for t, _ in rest], TOO_CLOSE)
    return tests, [x for x, n in zip(rest, near) if not n]


def apart(tests, rest):
    """One model learns every answer: what is left out for one of them isn't
    learnt for another either, or it would know the comment already."""
    left_out = [t for of in tests.values() for test in of for t, _ in test]
    out = {}
    for head, data in rest.items():
        near = close_to(left_out, [t for t, _ in data], TOO_CLOSE)
        out[head] = [x for x, n in zip(data, near) if not n]
    return out


# --- the model ---


def batches(data, chance):
    """The comments by chance in batches, but each batch of about one length:
    a batch is as wide as its longest comment, and half of them have under 14
    tokens (by chance alone two thirds of the work went into empty space)."""
    data = list(data)
    chance.shuffle(data)
    some = BATCH * 20
    near = [x for i in range(0, len(data), some) for x in sorted(data[i : i + some], key=lambda x: len(x[0]))]
    return [near[i : i + BATCH] for i in range(0, len(near), BATCH)]


def lessons(parts):
    """Every batch of every round, (answer, comments): the answers mixed."""
    chance, out = random.Random(SEED), []
    for _ in range(ROUNDS):
        one = [(head, b) for head, data in parts.items() for b in batches(data, chance)]
        chance.shuffle(one)
        out += one
    return out


class Model:
    """One model with a last step for each answer: learns from marked
    comments, then labels others."""

    def __init__(self, base, names, threads):
        """names: the labels of each answer."""
        import torch
        from transformers import AutoModel, AutoTokenizer

        self.torch, self.names = torch, names
        torch.set_num_threads(threads)
        torch.manual_seed(SEED)
        self.tok = AutoTokenizer.from_pretrained(base, local_files_only=True)
        # Its old last step gave the moods of other texts: left behind.
        self.net = AutoModel.from_pretrained(base, local_files_only=True, use_safetensors=True, add_pooling_layer=False)
        width, spread = self.net.config.hidden_size, self.net.config.initializer_range
        self.heads = torch.nn.ModuleDict({h: torch.nn.Linear(width, len(n)) for h, n in names.items()})
        for h in self.heads.values():
            h.weight.data.normal_(0.0, spread)
            h.bias.data.zero_()
        self.drop = torch.nn.Dropout(DROP)
        # Short numbers are faster only where the processor knows them.
        with open("/proc/cpuinfo") as f:
            self.short = bool(re.search(r"\b(avx512_bf16|amx_bf16)\b", f.read()))

    def first(self, texts, posts=None):
        """The first token's vector of each text, which stands for all of it
        (and for its post, if that is read with it)."""
        if posts:
            n = self.tok(texts, posts, truncation="longest_first", max_length=MAX_WITH_POST, padding=True, return_tensors="pt")
        else:
            n = self.tok(texts, truncation=True, max_length=MAX_TOKENS, padding=True, return_tensors="pt")
        return self.net(**n).last_hidden_state[:, 0]

    def cast(self):
        return self.torch.autocast("cpu", dtype=self.torch.bfloat16, enabled=self.short)

    def learn(self, parts):
        """parts: the comments to learn from, for each answer."""
        torch = self.torch
        self.net.train()
        plan, loss_of = lessons(parts), {}
        for head, data in parts.items():
            n = np.bincount([m for _, m in data], minlength=len(self.names[head]))
            loss_of[head] = torch.nn.CrossEntropyLoss(weight=torch.tensor((len(data) / (len(n) * n)) ** RARE, dtype=torch.float32))
        plain = [p for k, p in self.net.named_parameters() if "bias" in k or "LayerNorm" in k]
        heavy = [p for k, p in self.net.named_parameters() if not ("bias" in k or "LayerNorm" in k)]
        every = plain + heavy + list(self.heads.parameters())
        opt = torch.optim.AdamW([{"params": heavy, "lr": RATE, "weight_decay": DECAY}, {"params": plain, "lr": RATE, "weight_decay": 0.0},
                                 {"params": list(self.heads.parameters()), "lr": HEAD_RATE, "weight_decay": DECAY}])
        steps = len(plan)
        rate = torch.optim.lr_scheduler.LambdaLR(opt, lambda s: (s + 1) / WARM_UP if s < WARM_UP else max(LAST_RATE, 1 - (s - WARM_UP) / max(1, steps - WARM_UP)))
        began = time.monotonic()
        for s, (head, part) in enumerate(plan):
            with self.cast():
                out = self.heads[head](self.drop(self.first([t for t, _ in part])))
            loss_of[head](out.float(), torch.tensor([m for _, m in part])).backward()
            torch.nn.utils.clip_grad_norm_(every, 1.0)
            opt.step()
            opt.zero_grad(set_to_none=True)
            rate.step()
            if (s + 1) % 100 == 0 or s + 1 == steps:
                say(f"step {s + 1} of {steps}, {(time.monotonic() - began) / (s + 1):.1f} s each")
        self.net.eval()
        self.drop.eval()

    def read(self, texts, posts=None):
        """For each answer, the label of each text and how sure it is. posts:
        what each was written under, to be read with it."""
        torch = self.torch
        out = {h: [None] * len(texts) for h in self.names}
        # Texts of one length together: less empty space to work through.
        order = sorted(range(len(texts)), key=lambda i: len(texts[i]) + len(posts[i] if posts else ""))
        with torch.inference_mode(), self.cast():
            for i in range(0, len(order), 64):
                at = order[i : i + 64]
                first = self.first([texts[j] for j in at], [posts[j] for j in at] if posts else None)
                for h, names in self.names.items():
                    p = self.heads[h](first).float().softmax(-1)
                    for j, v, k in zip(at, *(x.tolist() for x in p.max(-1))):
                        out[h][j] = (names[k], min(1.0, v))
        return out


def score(got, tests, names):
    """How many of 100 are right, the average of the labels; and for each
    label how many of its comments were found, and how many of those called so
    are."""
    table = np.zeros((len(names), len(names)), int)  # marked, called
    for (_, m), (label, _) in zip(tests, got):
        table[m, names.index(label)] += 1
    right, marked_so, called_so = table.diagonal(), table.sum(1), table.sum(0)
    found = 100 * right / np.maximum(1, marked_so)
    true = 100 * right / np.maximum(1, called_so)
    return found.mean(), ", ".join(f"{k}: found {f:.1f}, right {t:.1f}" for k, f, t in zip(names, found, true))


# --- the server ---


def make_handler(state):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, fmt, *args):  # no request log: nothing about a text
            pass

        def answer(self, status, obj):
            body = json.dumps(obj).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            if status >= 400:  # what was sent may not have been read
                self.send_header("Connection", "close")
                self.close_connection = True
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            if self.path == "/healthz":
                return self.answer(200 if state["ready"] else 503, {"ready": state["ready"]})
            if self.path == "/v1/sets":
                return self.answer(200 if state["sets"] else 503, state["sets"] or {"error": "not yet"})
            return self.answer(404, {"error": "not found"})

        def do_POST(self):
            if self.path != "/v1/classify":
                return self.answer(404, {"error": "not found"})
            if not state["ready"]:
                return self.answer(503, {"error": "still learning"})
            try:
                n = int(self.headers.get("Content-Length", ""))
            except ValueError:
                n = -1
            if not 0 <= n <= MAX_BYTES:
                return self.answer(413, {"error": "no length given, or too long"})
            try:
                asked = json.loads(self.rfile.read(n))
                texts, posts = asked["texts"], asked.get("posts")
                for some in (texts, posts) if posts is not None else (texts,):
                    if not isinstance(some, list) or not 0 < len(some) <= MAX_TEXTS or len(some) != len(texts) or not all(isinstance(t, str) for t in some):
                        raise ValueError
            except (ValueError, KeyError, TypeError, AttributeError):
                return self.answer(400, {"error": f"expected 1 to {MAX_TEXTS} texts, and as many posts or none"})
            texts = [" ".join(t.split()) for t in texts]
            posts = posts and [" ".join(t.split()) for t in posts]
            items = [{} for _ in texts]
            with state["lock"]:
                for head, got in state["model"].read(texts, posts).items():
                    for item, (label, sure) in zip(items, got):
                        item[head] = {"label": label, "score": sure}
            return self.answer(200, {"items": items})

    return Handler


def prepare(state):
    heads = os.environ.get("CLASSIFY_HEADS", ",".join(TASKS)).split(",")
    folder, threads = os.environ.get("CLASSIFY_MODELS", "/models"), int(os.environ.get("CLASSIFY_THREADS", "4"))
    tests, rest = {}, {}
    data = {head: marked(folder, TASKS[head]) for head in heads}
    for head in heads:
        tests[head], rest[head] = split(data[head], TASKS[head])
    rest = apart(tests, rest)
    for head in heads:
        task = TASKS[head]
        counts = np.bincount([m for _, m, _ in data[head]], minlength=len(task.labels)).tolist()
        say(f"{head}: {len(data[head])} marked comments ({', '.join(f'{k} {n}' for k, n in zip(task.labels, counts))}); "
            f"learns from {len(rest[head])}, none close to the {sum(map(len, tests[head]))} left out")
    state["sets"] = {h: {"labels": TASKS[h].labels, "test": [x for test in tests[h] for x in test], "learn": rest[h]} for h in heads}
    model = Model(os.path.join(folder, os.environ.get("CLASSIFY_BASE", "camelbert-da")), {h: TASKS[h].labels for h in heads}, threads)
    say(f"short numbers: {model.short}")
    model.learn(rest)
    low = []
    for head in heads:
        for src, test in zip(TASKS[head].sources, tests[head]):
            if not test:
                continue
            began = time.monotonic()
            got = model.read([t for t, _ in test])[head]
            speed = len(got) / max(time.monotonic() - began, 1e-9)
            right, each = score(got, test, TASKS[head].labels)
            say(f"RESULT {head}, {src.file}: {right:.1f} of 100 right of {len(test)} comments left out ({each}); {speed:.0f} comments a second, all answers")
            if right < src.lowest:
                low.append(f"{head} is under {src.lowest}")
    if low:
        raise SystemExit(f"classify: {', '.join(low)}: something isn't as it was when this was tried")
    state["model"], state["ready"] = model, True
    say("ready: " + ", ".join(heads))


def main():
    state = {"ready": False, "sets": None, "model": None, "lock": threading.Lock()}
    host, port = os.environ.get("CLASSIFY_HOST", "0.0.0.0"), int(os.environ.get("CLASSIFY_PORT", "8080"))
    srv = ThreadingHTTPServer((host, port), make_handler(state))
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    prepare(state)
    signal.pause()


if __name__ == "__main__":
    main()
