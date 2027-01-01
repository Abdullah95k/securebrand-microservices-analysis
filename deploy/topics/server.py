"""Ready-made topic classifiers beside sb-analysis (docs/runbooks/analysis.md,
"A method for each task"): says how well topics fit a text, with open models
that were never shown a text or a topic of ours. Only for the test of them
("sb-analysis specialists --ready").

  GET  /healthz   200 {"models": {"<folder>": {"kind": "pairs", "answers": []}, ...}}
  POST /v1/fit    {"model": "<folder>", "texts": ["..."], "labels": [["...", "..."]], "at_once": 0}
                  200 {"scores": [[0.93, 0.02]]}

A model is a folder under TOPICS_MODELS, and its config.json says its kind:

  together   GLiClass: reads a text with all its labels at once. A model of
             the same make that has learnt our topics can take its place.
             at_once: read at most so many labels at once (0: all)
  pairs      reads a text with one label after the other, each a whole
             sentence, and says whether it follows from the text
  fixed      has answers of its own, and is sent no labels

Each score is 0 to 1, for itself: several topics can fit, or none. One model
is in memory at a time. No text is stored, and nothing about one is logged.
"""

import gc
import json
import os
import re
import signal
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

MAX_BYTES = 8 << 20
MAX_TEXTS, MAX_LABELS = 64, 200
# Tokens of a text with what stands beside it, in one reading.
MAX_TOKENS = {"together": 1024, "pairs": 512, "fixed": 512}
BATCH = {"together": 8, "pairs": 32, "fixed": 32}


def say(msg):
    print("topics:", msg, flush=True)


def kind_of(folder):
    """What a model is, and its own answers."""
    with open(os.path.join(folder, "config.json"), encoding="utf-8") as f:
        config = json.load(f)
    if config.get("model_type") == "GLiClass":
        return {"kind": "together", "answers": []}
    names = [name for _, name in sorted(config["id2label"].items(), key=lambda x: int(x[0]))]
    if "entailment" in names:
        return {"kind": "pairs", "answers": []}
    return {"kind": "fixed", "answers": names}


def parts(labels, at_once):
    """The places of the labels in as few readings as at_once allows, each
    about as long, and the first and best candidates spread over all."""
    n = -(-len(labels) // at_once) if at_once else 1
    return [list(range(i, len(labels), n)) for i in range(n)]


class Model:
    def __init__(self, folder, about, threads):
        import torch
        from transformers import AutoModelForSequenceClassification, AutoTokenizer

        torch.set_num_threads(threads)
        self.torch, self.about = torch, about
        self.most, self.batch = MAX_TOKENS[about["kind"]], BATCH[about["kind"]]
        self.tok = AutoTokenizer.from_pretrained(folder, local_files_only=True)
        if about["kind"] == "together":
            from gliclass import GLiClassModel, ZeroShotClassificationPipeline

            # As exact as the others: the file's numbers are short ones, which
            # many processors are slow with.
            net = GLiClassModel.from_pretrained(folder, local_files_only=True, use_safetensors=True).float().eval()
            self.pipe = ZeroShotClassificationPipeline(net, self.tok, classification_type="multi-label", device="cpu", progress_bar=False, max_length=self.most)
        else:
            self.net = AutoModelForSequenceClassification.from_pretrained(folder, local_files_only=True, use_safetensors=True).float().eval()
        # Short numbers are faster only where the processor knows them.
        with open("/proc/cpuinfo") as f:
            self.short = bool(re.search(r"\b(avx512_bf16|amx_bf16)\b", f.read()))

    def fit(self, texts, labels, at_once):
        with self.torch.inference_mode(), self.torch.autocast("cpu", dtype=self.torch.bfloat16, enabled=self.short):
            return getattr(self, self.about["kind"])(texts, labels, at_once)

    def together(self, texts, labels, at_once):
        out = [[0.0] * len(ls) for ls in labels]
        asks = [(i, places) for i, ls in enumerate(labels) for places in parts(ls, at_once)]
        # Of about one length in a batch, which is as wide as its longest.
        asks.sort(key=lambda a: len(texts[a[0]]) + sum(len(labels[a[0]][p]) for p in a[1]))
        for b in range(0, len(asks), self.batch):
            some = asks[b : b + self.batch]
            got = self.pipe([texts[i] for i, _ in some], [[labels[i][p] for p in places] for i, places in some], threshold=0.0, batch_size=self.batch)
            for (i, places), scores in zip(some, got, strict=True):
                for p, s in zip(places, scores, strict=True):
                    out[i][p] = s["score"]
        return out

    def logits(self, firsts, seconds=None):
        """The last step's numbers for each text, or pair of texts."""
        sizes = [len(a) + len(b) for a, b in zip(firsts, seconds or [""] * len(firsts), strict=True)]
        order, out = sorted(range(len(firsts)), key=sizes.__getitem__), [None] * len(firsts)
        for b in range(0, len(order), self.batch):
            at = order[b : b + self.batch]
            second = [[seconds[i] for i in at]] if seconds else []
            n = self.tok([firsts[i] for i in at], *second, truncation="only_first", max_length=self.most, padding=True, return_tensors="pt")
            for i, row in zip(at, self.net(**n).logits.float(), strict=True):
                out[i] = row
        return self.torch.stack(out)

    def pairs(self, texts, labels, at_once):
        asks = [(t, label) for t, ls in zip(texts, labels, strict=True) for label in ls]
        yes = int(self.net.config.label2id["entailment"])
        got = iter(self.logits([t for t, _ in asks], [label for _, label in asks]).softmax(-1)[:, yes].tolist())
        return [[next(got) for _ in ls] for ls in labels]

    def fixed(self, texts, labels, at_once):
        return self.logits(texts).sigmoid().tolist()


class Models:
    """The folders' models, one in memory at a time."""

    def __init__(self, folder, threads, load=Model):
        self.folder, self.threads, self.load = folder, threads, load
        names = [n for n in sorted(os.listdir(folder)) if os.path.isfile(os.path.join(folder, n, "config.json"))]
        self.about = {n: kind_of(os.path.join(folder, n)) for n in names}
        self.lock, self.name, self.model = threading.Lock(), None, None

    def fit(self, name, texts, labels, at_once):
        with self.lock:
            if name != self.name:
                self.name = self.model = None
                gc.collect()
                self.model = self.load(os.path.join(self.folder, name), self.about[name], self.threads)
                self.name = name
                say(f"{name} is in memory")
            return self.model.fit(texts, labels, at_once)


def strings(x, most):
    return isinstance(x, list) and 0 < len(x) <= most and all(isinstance(s, str) and s for s in x)


def asked(body, about):
    """What a request asks for, or an error that says nothing of a text."""
    try:
        a = json.loads(body)
        name, texts, labels, at_once = a["model"], a["texts"], a.get("labels"), a.get("at_once", 0)
    except (ValueError, KeyError, TypeError, AttributeError):
        raise ValueError('expected {"model", "texts", "labels"}') from None
    if not isinstance(name, str) or name not in about:
        raise ValueError("no such model")
    if not strings(texts, MAX_TEXTS):
        raise ValueError(f"expected 1 to {MAX_TEXTS} texts")
    if about[name]["kind"] == "fixed":
        if labels:
            raise ValueError("this model has answers of its own")
    elif not isinstance(labels, list) or len(labels) != len(texts) or not all(strings(ls, MAX_LABELS) for ls in labels):
        raise ValueError(f"expected 1 to {MAX_LABELS} labels for each text")
    if not isinstance(at_once, int) or at_once < 0:
        raise ValueError("at_once is a number of labels")
    return name, texts, labels, at_once


def make_handler(models):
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
                return self.answer(200, {"models": models.about})
            return self.answer(404, {"error": "not found"})

        def do_POST(self):
            if self.path != "/v1/fit":
                return self.answer(404, {"error": "not found"})
            try:
                n = int(self.headers.get("Content-Length", ""))
            except ValueError:
                n = -1
            if not 0 <= n <= MAX_BYTES:
                return self.answer(413, {"error": "no length given, or too long"})
            try:
                what = asked(self.rfile.read(n), models.about)
            except ValueError as e:
                return self.answer(400, {"error": str(e)})
            try:
                scores = models.fit(*what)
            except Exception as e:  # its message may repeat a text
                say(f"{what[0]} failed: {type(e).__name__}")
                return self.answer(500, {"error": type(e).__name__})
            return self.answer(200, {"scores": scores})

    return Handler


def main():
    models = Models(os.environ.get("TOPICS_MODELS", "/models"), int(os.environ.get("TOPICS_THREADS", "4")))
    host, port = os.environ.get("TOPICS_HOST", "0.0.0.0"), int(os.environ.get("TOPICS_PORT", "8080"))
    srv = ThreadingHTTPServer((host, port), make_handler(models))
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    say("models: " + ", ".join(f"{n} ({a['kind']})" for n, a in models.about.items()))
    srv.serve_forever()


if __name__ == "__main__":
    main()
