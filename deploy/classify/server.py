"""sb-analysis's small comment classifier (the owner's D-172): the mood of a
comment and whether it insults, from small models of our own.

It trains when it starts: an open Arabic model (CAMeLBERT, Apache 2.0) learns
the mood from 14,000 public comments in Iraqi Arabic (IRAQIDSAD, BSD 2-Clause)
and insults from 4,000 public comments on Arabic news posts (MPOLD, Apache
2.0), all marked by people. First it leaves a part of each out and says how
many of those it gets right; then it learns from all. No text of ours and no
answer of another model is used for that. What it learned stays on its own
disk.

  POST /v1/classify   {"texts": ["...", "..."]}
  GET  /healthz       200 once it can answer
  GET  /v1/sets       the public comments it learns from and those it leaves
                      out, so that another way of reading can be measured on
                      the same ones ("sb-analysis marks vectors")

The answer is the one internal/eval's Classifier reads: one item per text, in
order, {"sentiment": {"label": "negative", "score": 0.93}, "toxicity": ...}.

No text is stored, and nothing about one is logged.
"""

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
MAX_TOKENS = 96
SHORTEST, LONGEST = 4, 499  # letters of a comment it learns from
TOO_CLOSE = 0.5
SEED = 1
BATCH = 32
RATE, DECAY, WARM_UP, LAST_RATE = 3e-5, 0.01, 50, 0.02


@dataclass
class Task:
    """Something to learn: where its marked comments are and what the marks
    mean. leave_out: how many comments of each label the first training leaves
    out. lowest: how many of 100 it must get right of those, the average of
    the labels, or the server doesn't open."""

    file: str
    text: str  # the workbook's columns
    mark: str
    labels: dict  # mark: label
    leave_out: dict
    lowest: float

    def names(self):
        return list(self.labels.values())


# The names and labels are internal/eval's Heads.
TASKS = {
    "sentiment": Task("IRAQIDSAD.xlsx", "A", "B", {"0": "positive", "1": "negative", "2": "neutral"},
                      {"positive": 1000, "negative": 1000, "neutral": 1000}, 86),
    # The marks don't say how bad an insult is: every one is the milder label.
    "toxicity": Task("MPOLD.xlsx", "C", "D", {"Non-Offensive": "none", "Offensive": "mild"}, {"none": 665, "mild": 135}, 76),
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


def marked(path, task):
    """The comments with one mark: (text, the label's place). Texts that
    people marked in two ways are left out."""
    places = {m: i for i, m in enumerate(task.labels)}
    marks = {}
    for text, mark in rows(path, task.text, task.mark):
        text, mark = " ".join(text.split()), re.sub(r"\.0+$", "", mark.strip())
        if mark in places and SHORTEST <= len(text) <= LONGEST:  # the heading isn't
            marks.setdefault(text, set()).add(places[mark])
    return [(t, next(iter(m))) for t, m in marks.items() if len(m) == 1]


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
    """A test part with so many of each label, and the comments to learn from
    that say something else than every one of it."""
    rng = random.Random(SEED)
    data = sorted(data)
    rng.shuffle(data)
    tests, rest, room = [], [], [task.leave_out[name] for name in task.names()]
    for t, m in data:
        if room[m] > 0:
            room[m] -= 1
            tests.append((t, m))
        else:
            rest.append((t, m))
    near = close_to([t for t, _ in tests], [t for t, _ in rest], TOO_CLOSE)
    return tests, [x for x, n in zip(rest, near) if not n]


# --- the models ---


def batches(data):
    """The comments by chance in batches, but each batch of about one length:
    a batch is as wide as its longest comment, and half of them have under 14
    tokens (by chance alone two thirds of the work went into empty space)."""
    chance = random.Random(SEED)
    data = list(data)
    chance.shuffle(data)
    some = BATCH * 25
    near = [x for i in range(0, len(data), some) for x in sorted(data[i : i + some], key=lambda x: len(x[0]))]
    parts = [near[i : i + BATCH] for i in range(0, len(near), BATCH)]
    chance.shuffle(parts)
    return parts


class Model:
    """One task's model: learns from marked comments, then labels others."""

    def __init__(self, base, names, threads):
        import torch
        from transformers import AutoModelForSequenceClassification, AutoTokenizer

        self.torch, self.names = torch, names
        torch.set_num_threads(threads)
        self.tok = AutoTokenizer.from_pretrained(base, local_files_only=True)
        # Its old last step gave the moods of other texts: begun anew (learn).
        self.make = lambda: AutoModelForSequenceClassification.from_pretrained(
            base, local_files_only=True, use_safetensors=True, num_labels=len(names), ignore_mismatched_sizes=True
        )
        self.net = None
        # Short numbers are faster only where the processor knows them.
        with open("/proc/cpuinfo") as f:
            self.short = bool(re.search(r"\b(avx512_bf16|amx_bf16)\b", f.read()))

    def numbers(self, texts):
        return self.tok(texts, truncation=True, max_length=MAX_TOKENS, padding=True, return_tensors="pt")

    def cast(self):
        return self.torch.autocast("cpu", dtype=self.torch.bfloat16, enabled=self.short)

    def learn(self, data):
        torch = self.torch
        torch.manual_seed(SEED)
        net = self.make()
        net.classifier.weight.data.normal_(0.0, net.config.initializer_range)
        net.classifier.bias.data.zero_()
        net.train()
        parts = batches(data)
        # A rare label counts for more, so it isn't simply never given.
        n = np.bincount([m for _, m in data], minlength=len(self.names))
        loss_of = torch.nn.CrossEntropyLoss(weight=torch.tensor(len(data) / (len(n) * n), dtype=torch.float32))
        plain = [p for k, p in net.named_parameters() if "bias" in k or "LayerNorm" in k]
        heavy = [p for k, p in net.named_parameters() if not ("bias" in k or "LayerNorm" in k)]
        opt = torch.optim.AdamW([{"params": heavy, "weight_decay": DECAY}, {"params": plain, "weight_decay": 0.0}], lr=RATE)
        steps = len(parts)

        def rate(s):
            return (s + 1) / WARM_UP if s < WARM_UP else max(LAST_RATE, 1 - (s - WARM_UP) / max(1, steps - WARM_UP))

        plan = torch.optim.lr_scheduler.LambdaLR(opt, rate)
        began = time.monotonic()
        for s, part in enumerate(parts):
            with self.cast():
                out = net(**self.numbers([t for t, _ in part])).logits
            loss = loss_of(out.float(), torch.tensor([m for _, m in part]))
            loss.backward()
            torch.nn.utils.clip_grad_norm_(net.parameters(), 1.0)
            opt.step()
            opt.zero_grad(set_to_none=True)
            plan.step()
            if (s + 1) % 50 == 0 or s + 1 == steps:
                say(f"step {s + 1} of {steps}, {(time.monotonic() - began) / (s + 1):.1f} s each")
        net.eval()
        self.net = net

    def read(self, texts):
        """The label of each text and how sure it is."""
        torch = self.torch
        out = [None] * len(texts)
        # Texts of one length together: less empty space to work through.
        order = sorted(range(len(texts)), key=lambda i: len(texts[i]))
        with torch.inference_mode(), self.cast():
            for i in range(0, len(order), 64):
                at = order[i : i + 64]
                p = self.net(**self.numbers([texts[j] for j in at])).logits.float().softmax(-1)
                for j, v, k in zip(at, *(x.tolist() for x in p.max(-1))):
                    out[j] = (self.names[k], min(1.0, v))
        return out

    def keep(self, folder):
        self.net.save_pretrained(folder, safe_serialization=True)
        h = hashlib.sha256()
        with open(os.path.join(folder, "model.safetensors"), "rb") as f:
            for b in iter(lambda: f.read(1 << 20), b""):
                h.update(b)
        return h.hexdigest()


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
                texts = json.loads(self.rfile.read(n))["texts"]
                if not isinstance(texts, list) or not 0 < len(texts) <= MAX_TEXTS or not all(isinstance(t, str) for t in texts):
                    raise ValueError
            except (ValueError, KeyError, TypeError):
                return self.answer(400, {"error": f"expected 1 to {MAX_TEXTS} texts"})
            texts = [" ".join(t.split()) for t in texts]
            items = [{} for _ in texts]
            with state["lock"]:
                for head, model in state["models"].items():
                    for item, (label, sure) in zip(items, model.read(texts)):
                        item[head] = {"label": label, "score": sure}
            return self.answer(200, {"items": items})

    return Handler


def taught(head, task, tests, rest, folder, keep, threads):
    """A task's model: learns, is measured, then learns from everything."""
    names = task.names()
    model = Model(folder, names, threads)
    data = marked(os.path.join(folder, task.file), task)
    counts = np.bincount([m for _, m in data], minlength=len(names)).tolist()
    say(f"{head}: {len(data)} marked comments ({', '.join(f'{k} {n}' for k, n in zip(names, counts))}); short numbers: {model.short}")
    say(f"{head}: first from {len(rest)}, none close to the {len(tests)} left out")
    model.learn(rest)
    began = time.monotonic()
    got = model.read([t for t, _ in tests])
    speed = len(tests) / max(time.monotonic() - began, 1e-9)
    right, each = score(got, tests, names)
    say(f"RESULT {head}: {right:.1f} of 100 right of the comments left out ({each}); {speed:.0f} comments a second")
    if right < task.lowest:
        raise SystemExit(f"classify: {head} is under {task.lowest}: something isn't as it was when this was tried")
    say(f"{head}: now from all {len(data)}")
    model.learn(data)
    folder = os.path.join(keep, head)
    os.makedirs(folder, exist_ok=True)
    say(f"{head}: done; what it learned has the SHA-256 {model.keep(folder)}")
    return model


def prepare(state):
    heads = os.environ.get("CLASSIFY_HEADS", ",".join(TASKS)).split(",")
    folder = os.environ.get("CLASSIFY_MODELS", "/models")
    parts = {head: split(marked(os.path.join(folder, TASKS[head].file), TASKS[head]), TASKS[head]) for head in heads}
    state["sets"] = {head: {"labels": TASKS[head].names(), "test": tests, "learn": rest} for head, (tests, rest) in parts.items()}
    for head, (tests, rest) in parts.items():
        state["models"][head] = taught(head, TASKS[head], tests, rest, folder,
                                       os.environ.get("CLASSIFY_DIR", "/tmp/classify"), int(os.environ.get("CLASSIFY_THREADS", "4")))
    state["ready"] = True
    say("ready: " + ", ".join(heads))


def main():
    state = {"ready": False, "sets": None, "models": {}, "lock": threading.Lock()}
    host, port = os.environ.get("CLASSIFY_HOST", "0.0.0.0"), int(os.environ.get("CLASSIFY_PORT", "8080"))
    srv = ThreadingHTTPServer((host, port), make_handler(state))
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    prepare(state)
    signal.pause()


if __name__ == "__main__":
    main()
