"""Face models side by side (D-133), for a test: one stored crop in, one
vector per model out. The live face server (server.py) knows nothing of it.

  POST /v1/vectors?models=a,b   a stored crop's bytes (112x112 JPEG, aligned
                                to ArcFace's 5 points); without models: all
  GET  /healthz                 the models, today's first

The models are in models.json (COMPARE_MODELS), each a file of the image
with its licence and source beside it:
  kind    sface: OpenCV's FaceRecognizerSF, as live
          arcface: an ONNX file that takes 1x3x112x112, each value
          (v - 127.5) / 127.5
  order   an arcface model's colours: rgb (red first, the default) or bgr
  mirror  also as "<name>+mirror": the crop's and its mirror image's
          vectors added up

Vectors come back L2-normalised, with each model's milliseconds. Nothing is
stored and nothing about a crop is logged.
"""

import json
import os
import signal
import sys
import threading
import time
from http.server import ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

import cv2
import numpy as np

import server

SIDE = 112
MIRROR = "+mirror"


class SFace:
    def __init__(self, path, order=None):
        if order is not None:
            raise ValueError("sface has its own order of colours")
        self.net = cv2.FaceRecognizerSF.create(path, "")

    def embed(self, crop):
        # A copy: OpenCV gives the same memory again at the next call.
        return np.array(self.net.feature(crop), np.float32).reshape(-1)


class ArcFace:
    def __init__(self, path, order="rgb"):
        if order not in ("rgb", "bgr"):
            raise ValueError(f"order {order!r}: rgb or bgr")
        self.net, self.red_first = cv2.dnn.readNetFromONNX(path), order == "rgb"

    def embed(self, crop):
        # OpenCV reads a picture blue first.
        self.net.setInput(cv2.dnn.blobFromImage(crop, 1 / 127.5, (SIDE, SIDE), (127.5, 127.5, 127.5), swapRB=self.red_first))
        return np.array(self.net.forward(), np.float32).reshape(-1)


KINDS = {"sface": SFace, "arcface": ArcFace}


def normalise(name, vec):
    norm = float(np.linalg.norm(vec))
    if not np.isfinite(norm) or not norm > 0:
        raise RuntimeError(f"{name} gave a vector of length {norm}")
    return vec / norm


class Models:
    """One worker's models; OpenCV's networks are not shared by threads."""

    def __init__(self, specs, kinds=None):
        kinds = kinds or KINDS
        self.models = [
            (s["name"], kinds[s["kind"]](s["file"], **{k: s[k] for k in ("order",) if k in s}), bool(s.get("mirror"))) for s in specs
        ]

    def names(self):
        out = []
        for name, _, mirror in self.models:
            out += [name, name + MIRROR] if mirror else [name]
        return out

    def vectors(self, crop, want):
        vectors, ms = {}, {}
        for name, model, _ in self.models:
            both = name + MIRROR in want
            if name not in want and not both:
                continue
            t0 = time.perf_counter()
            plain = model.embed(crop)
            t1 = time.perf_counter()
            if name in want:
                vectors[name], ms[name] = normalise(name, plain), t1 - t0
            if both:
                summed = plain + model.embed(cv2.flip(crop, 1))
                vectors[name + MIRROR] = normalise(name + MIRROR, summed)
                ms[name + MIRROR] = time.perf_counter() - t0
        return {
            "vectors": {n: [round(float(x), 6) for x in v] for n, v in vectors.items()},
            "ms": {n: round(s * 1000, 3) for n, s in ms.items()},
        }


def make_handler(pool, names):
    class Handler(server.make_handler(pool)):
        server_version = "sb-analysis-faces-compare"

        def do_GET(self):
            if urlparse(self.path).path == "/healthz":
                self.send_json(200, {"status": "ok", "models": names})
            else:
                self.fail(404, "not found")

        def do_POST(self):
            url = urlparse(self.path)
            if url.path != "/v1/vectors":
                return self.fail(404, "not found")
            length = self.headers.get("Content-Length")
            if length is None or not length.isdigit():
                return self.fail(411, "Content-Length required")
            if int(length) > server.MAX_BYTES:
                return self.fail(413, f"larger than {server.MAX_BYTES} bytes")
            asked = parse_qs(url.query).get("models", [""])[-1]
            want = [n for n in asked.split(",") if n] or names
            if not set(want) <= set(names):
                return self.fail(400, "unknown model")
            crop = server.decode(self.rfile.read(int(length)))
            if crop is None or crop.shape[:2] != (SIDE, SIDE):
                return self.fail(415, f"not a crop of {SIDE}x{SIDE} pixels")
            try:
                out = pool.run(lambda m: m.vectors(crop, want))
            except Exception as e:  # noqa: BLE001 - the caller retries
                print(f"compare: {type(e).__name__}: {e}", file=sys.stderr, flush=True)
                return self.fail(500, "no vectors")
            self.send_json(200, out)

    return Handler


def main():
    path = os.environ.get("COMPARE_MODELS", os.path.join(os.path.dirname(os.path.abspath(__file__)), "models.json"))
    with open(path, encoding="utf-8") as f:
        specs = json.load(f)["models"]
    cv2.setNumThreads(int(os.environ.get("FACES_THREADS", "1")))
    first = Models(specs)
    ready = [first]
    workers = int(os.environ.get("FACES_WORKERS", "1"))
    pool = server.Pool(lambda: ready.pop() if ready else Models(specs), workers)
    srv = ThreadingHTTPServer((os.environ.get("COMPARE_HOST", "127.0.0.1"), int(os.environ.get("FACES_PORT", "8080"))),
                              make_handler(pool, first.names()))
    srv.daemon_threads = True

    def stop(*_):
        threading.Thread(target=srv.shutdown, daemon=True).start()

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    print(f"compare: {', '.join(first.names())}; {workers} worker(s), port {srv.server_address[1]}", flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()
