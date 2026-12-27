"""sb-analysis's vector server (D-154): BGE-M3 on CPU, its weights in 8 bits.

The model is BAAI's (MIT); convert.py makes the 8-bit file from the ONNX file
BAAI publishes, and the image is built with it, pinned by SHA-256.

  POST /embed    {"inputs": ["<text>", ...]}: a list of vectors, one per
                 text, in order, each of length 1 (cosine similarity is a dot
                 product). The form of Hugging Face's text-embeddings-inference,
                 so internal/embed's client asks either. A text longer than
                 EMBED_MAX_TOKENS is cut.
  GET  /health

One request is worked on at a time, with EMBED_THREADS threads: more at once
would only share them. Nothing is stored and nothing about a text is logged.
"""

import json
import os
import signal
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import numpy as np

# onnxruntime sends usage events to Microsoft unless this is set before it is
# loaded (its Privacy.md, "Disabling Telemetry").
os.environ["ORT_DISABLE_TELEMETRY"] = "1"

MODEL = "bge-m3-int8"
DIMS = 1024
MAX_BYTES = int(os.environ.get("EMBED_MAX_BYTES", str(8 << 20)))
MAX_TEXTS = int(os.environ.get("EMBED_MAX_TEXTS", "256"))
# The model takes 8,192, but the memory of one text grows with the square of
# its tokens. 2,048 are about 3,000 Arabic letters.
MAX_TOKENS = int(os.environ.get("EMBED_MAX_TOKENS", "2048"))
# Texts of about the same length run together, up to this many tokens with
# what fills the shorter ones up. More at once is slower: 4,096 took about 40%
# longer on short texts (27 Dec 2026).
RUN_TOKENS = int(os.environ.get("EMBED_RUN_TOKENS", "1024"))


class BadRequest(Exception):
    pass


def parse(body):
    """The texts of a request; BadRequest says what is wrong, never a text."""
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
    return texts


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


class Model:
    """The tokenizer and the network."""

    def __init__(self, model, tokenizer, threads):
        import onnxruntime as ort
        import tokenizers

        tokenizers.set_max_threads(threads)
        self.tokenizer = tokenizers.Tokenizer.from_file(tokenizer).compile()
        self.cut = tokenizers.Truncation(MAX_TOKENS)
        opts = ort.SessionOptions()
        opts.intra_op_num_threads = threads
        opts.inter_op_num_threads = 1
        # Idle threads sleep: the server shares its machine.
        opts.add_session_config_entry("session.intra_op.allow_spinning", "0")
        self.session = ort.InferenceSession(model, opts, providers=["CPUExecutionProvider"])

    def tokens(self, texts):
        return [e.ids for e in self.tokenizer.encode_batch(texts, padding=None, truncation=self.cut)]

    def first(self, ids, mask):
        """The first token's vector of each text."""
        return self.session.run(["sentence_embedding"], {"input_ids": ids, "attention_mask": mask})[0]


def embed(model, texts, run_tokens=None):
    """The texts' vectors, each of length 1."""
    ids = model.tokens(texts)
    out = np.zeros((len(texts), DIMS), np.float32)
    for group in runs([len(t) for t in ids], run_tokens or RUN_TOKENS):
        n = max(len(ids[i]) for i in group)
        batch = np.ones((len(group), n), np.int64)  # 1 fills up (<pad>)
        mask = np.zeros((len(group), n), np.int64)
        for row, i in enumerate(group):
            batch[row, :len(ids[i])] = ids[i]
            mask[row, :len(ids[i])] = 1
        vecs = np.asarray(model.first(batch, mask), np.float32)
        if vecs.shape != (len(group), DIMS):
            raise RuntimeError(f"the model gave {vecs.shape}")
        norms = np.linalg.norm(vecs, axis=1, keepdims=True)
        if not np.all(np.isfinite(norms) & (norms > 0)):
            raise RuntimeError("the model gave a vector without a direction")
        out[group] = vecs / norms
    return out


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
                self.send_json(200, {"status": "ok", "model": MODEL, "dims": DIMS})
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
                texts = parse(self.rfile.read(int(length)))
            except BadRequest as e:
                return self.fail(400, str(e))
            try:
                with lock:
                    vecs = embed(model, texts)
            except Exception as e:  # noqa: BLE001 - the caller tries again
                print(f"embed: {type(e).__name__}", file=sys.stderr, flush=True)
                return self.fail(500, "no vectors")
            self.send_json(200, [[round(float(x), 6) for x in v] for v in vecs])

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
    print(f"embed: {MODEL} loaded, {threads} threads, port {srv.server_address[1]}", flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()
