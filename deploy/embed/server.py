"""sb-analysis's vector server (D-154): BGE-M3 on CPU, its weights in 8 bits,
or another model by its settings.

BGE-M3 is BAAI's (MIT); convert.py makes the 8-bit file from the ONNX file
BAAI publishes, and the image is built with it, pinned by SHA-256.

  POST /embed    {"inputs": ["<text>", ...]}: a list of vectors, one per
                 text, in order, each of length 1 (cosine similarity is a dot
                 product). The form of Hugging Face's text-embeddings-inference,
                 so internal/embed's client asks either. A text longer than
                 EMBED_MAX_TOKENS is cut. With "encoding_format": "base64" a
                 vector is its 32-bit numbers, little-endian, in base64: half
                 the bytes, and next to no work. With "prompt_name": "query" the
                 texts are searches, not texts to be kept: some models want
                 other words in front of each (EMBED_QUERY_PREFIX).
  GET  /health   the model's name, its values, and whether searches differ

Another model: EMBED_NAME, EMBED_MODEL and EMBED_TOKENIZER (files),
EMBED_POOLING (how a text's vector comes out of the model: "output", the
file's own, by default; "cls", "mean" or "last" of its tokens),
EMBED_PREFIX and EMBED_QUERY_PREFIX, EMBED_PAD_ID.

One request is worked on at a time: its texts go through the model in groups
of about the same length, EMBED_THREADS groups side by side with one thread
each. That takes 2 to 3 times as many texts in a second as one group with all
the threads (27 Dec 2026, docs/design/text-vectors.md). So a caller sends many
texts at once, sorted by length when it has more than one request's worth.
Nothing is stored and nothing about a text is logged.
"""

import base64
import json
import os
import signal
import sys
import threading
from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import numpy as np

# onnxruntime sends usage events to Microsoft unless this is set before it is
# loaded (its Privacy.md, "Disabling Telemetry").
os.environ["ORT_DISABLE_TELEMETRY"] = "1"

NAME = os.environ.get("EMBED_NAME", "bge-m3-int8")
POOLING = os.environ.get("EMBED_POOLING", "output")
PREFIX = os.environ.get("EMBED_PREFIX", "")
QUERY_PREFIX = os.environ.get("EMBED_QUERY_PREFIX", PREFIX)
PAD_ID = int(os.environ.get("EMBED_PAD_ID", "1"))
MAX_BYTES = int(os.environ.get("EMBED_MAX_BYTES", str(8 << 20)))
MAX_TEXTS = int(os.environ.get("EMBED_MAX_TEXTS", "1024"))
# The model takes 8,192, but the memory of one text grows with the square of
# its tokens, and EMBED_THREADS of them run side by side: with 2,048 the server
# took 4.2 GB with 4 threads and 6.3 GB with 8. 1,024 are about 3,200 Arabic
# letters; long texts come in pieces of about 1,500.
MAX_TOKENS = int(os.environ.get("EMBED_MAX_TOKENS", "1024"))
# Texts of about the same length run together, up to this many tokens with
# what fills the shorter ones up. More at once is slower, and so is less
# (27 Dec 2026).
RUN_TOKENS = int(os.environ.get("EMBED_RUN_TOKENS", "256"))


class BadRequest(Exception):
    pass


def parse(body):
    """The texts of a request, with the words the model wants in front, and
    whether the vectors go back in base64; BadRequest says what is wrong,
    never a text."""
    try:
        req = json.loads(body)
    except ValueError:
        raise BadRequest("not JSON") from None
    texts = req.get("inputs") if isinstance(req, dict) else None
    if isinstance(texts, str):
        texts = [texts]
    if not isinstance(texts, list) or not texts or not all(isinstance(t, str) and t.strip() for t in texts):
        raise BadRequest("inputs: want a list of texts, none empty")
    if len(texts) > MAX_TEXTS:
        raise BadRequest(f"inputs: {len(texts)} texts, at most {MAX_TEXTS}")
    if req.get("prompt_name") not in (None, "query"):
        raise BadRequest('prompt_name: "query" or none')
    prefix = QUERY_PREFIX if req.get("prompt_name") else PREFIX
    return [prefix + t for t in texts], req.get("encoding_format") == "base64"


def runs(lengths, run_tokens):
    """The texts' places in groups for one run each, the shortest first."""
    out, group = [], []
    for i in sorted(range(len(lengths)), key=lengths.__getitem__):
        if group and (len(group) + 1) * lengths[i] > run_tokens:
            out.append(group)
            group = []
        group.append(i)
    if group:
        out.append(group)
    return out


def pool(hidden, mask, how):
    """Each text's vector out of its tokens' (the texts are filled up at the
    end)."""
    if how == "cls":
        return hidden[:, 0]
    if how == "last":
        return hidden[np.arange(len(hidden)), mask.sum(axis=1) - 1]
    if how == "mean":
        return (hidden * mask[:, :, None]).sum(axis=1) / mask.sum(axis=1, keepdims=True)
    raise ValueError(f"EMBED_POOLING: {how}")


def nothing(inputs):
    """No picture, no film and no sound, for a model that takes those too."""
    out = {}
    for i in inputs:
        if i.name in ("input_ids", "attention_mask", "token_type_ids", "position_ids"):
            continue
        if i.type != "tensor(float)" or not i.name.endswith("_features") or not all(isinstance(n, int) for n in i.shape[1:]):
            raise SystemExit(f"embed: the model wants {i.name}, which this server doesn't give")
        out[i.name] = np.zeros((0, *i.shape[1:]), np.float32)
    return out


class Model:
    """The tokenizer and the network."""

    def __init__(self, model, tokenizer, threads):
        import onnxruntime as ort
        import tokenizers

        tokenizers.set_max_threads(threads)
        self.tokenizer = tokenizers.Tokenizer.from_file(tokenizer).compile()
        self.cut = tokenizers.Truncation(MAX_TOKENS)
        opts = ort.SessionOptions()
        opts.intra_op_num_threads = 1
        opts.inter_op_num_threads = 1
        self.pool = ThreadPoolExecutor(threads)
        self.session = ort.InferenceSession(model, opts, providers=["CPUExecutionProvider"])
        self.inputs = {i.name for i in self.session.get_inputs()}
        self.none = nothing(self.session.get_inputs())
        outputs = [o.name for o in self.session.get_outputs()]
        self.output = "sentence_embedding" if POOLING == "output" else next(o for o in outputs if o != "sentence_embedding")
        if self.output not in outputs:
            raise SystemExit(f"embed: the model gives {outputs}: set EMBED_POOLING")
        self.dims = self.first(np.array([[0, 2]]), np.array([[1, 1]])).shape[1]

    def tokens(self, texts):
        return [e.ids for e in self.tokenizer.encode_batch(texts, padding=None, truncation=self.cut)]

    def first(self, ids, mask):
        """Each text's vector, not yet of length 1."""
        given = {"input_ids": ids, "attention_mask": mask, "token_type_ids": np.zeros_like(ids),
                 "position_ids": np.tile(np.arange(ids.shape[1]), (len(ids), 1)), **self.none}
        out = self.session.run([self.output], {k: v for k, v in given.items() if k in self.inputs})[0]
        return out if POOLING == "output" else pool(out, mask, POOLING)

    def map(self, do, groups):
        """do for each group, as many side by side as there are threads."""
        return self.pool.map(do, groups)


def embed(model, texts, run_tokens=None):
    """The texts' vectors, each of length 1."""
    ids = model.tokens(texts)
    out = np.zeros((len(texts), model.dims), np.float32)

    def one(group):
        n = max(len(ids[i]) for i in group)
        batch = np.full((len(group), n), PAD_ID, np.int64)
        mask = np.zeros((len(group), n), np.int64)
        for row, i in enumerate(group):
            batch[row, :len(ids[i])] = ids[i]
            mask[row, :len(ids[i])] = 1
        vecs = np.asarray(model.first(batch, mask), np.float32)
        if vecs.shape != (len(group), model.dims):
            raise RuntimeError(f"the model gave {vecs.shape}")
        norms = np.linalg.norm(vecs, axis=1, keepdims=True)
        if not np.all(np.isfinite(norms) & (norms > 0)):
            raise RuntimeError("the model gave a vector without a direction")
        out[group] = vecs / norms

    # The longest first, so that no thread is left with one at the end.
    for _ in model.map(one, runs([len(t) for t in ids], run_tokens or RUN_TOKENS)[::-1]):
        pass
    return out


def answer(vecs, as_base64):
    if as_base64:
        return [base64.b64encode(v.tobytes()).decode() for v in vecs.astype("<f4")]
    return [[round(float(x), 6) for x in v] for v in vecs]


def make_handler(model):
    lock = threading.Lock()

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"
        server_version = "sb-analysis-embed"

        def log_message(self, fmt, *args):  # no request log: nothing about a text
            pass

        def send_json(self, status, obj):
            b = json.dumps(obj, separators=(",", ":")).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(b)))
            self.end_headers()
            self.wfile.write(b)

        def fail(self, status, msg):
            self.close_connection = True
            self.send_json(status, {"error": msg})

        def do_GET(self):
            if self.path == "/health":
                self.send_json(200, {"status": "ok", "model": NAME, "dims": model.dims, "queries": QUERY_PREFIX != PREFIX})
            else:
                self.fail(404, "not found")

        def do_POST(self):
            if self.path != "/embed":
                return self.fail(404, "not found")
            length = self.headers.get("Content-Length")
            if length is None or not length.isdigit():
                return self.fail(411, "Content-Length required")
            if int(length) > MAX_BYTES:
                return self.fail(413, f"larger than {MAX_BYTES} bytes")
            try:
                texts, as_base64 = parse(self.rfile.read(int(length)))
            except BadRequest as e:
                return self.fail(400, str(e))
            try:
                with lock:
                    vecs = embed(model, texts)
            except Exception as e:  # noqa: BLE001 - the caller tries again
                print(f"embed: {type(e).__name__}", file=sys.stderr, flush=True)
                return self.fail(500, "no vectors")
            self.send_json(200, answer(vecs, as_base64))

    return Handler


def main():
    threads = int(os.environ.get("EMBED_THREADS", "4"))
    model = Model(os.environ.get("EMBED_MODEL", "/models/bge-m3-int8.onnx"),
                  os.environ.get("EMBED_TOKENIZER", "/models/tokenizer.json"), threads)
    srv = ThreadingHTTPServer(("0.0.0.0", int(os.environ.get("EMBED_PORT", "8080"))), make_handler(model))
    srv.daemon_threads = True

    def stop(*_):
        threading.Thread(target=srv.shutdown, daemon=True).start()

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    print(f"embed: {NAME} loaded, {threads} threads, port {srv.server_address[1]}", flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()
