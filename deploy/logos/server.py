"""sb-analysis's logo finder (docs/design/logos.md).

Finds the places in a picture that hold a logo or an emblem with OWLv2, and
turns each into a fingerprint with SigLIP 2, on CPU. Both are Google's
(Apache 2.0), as ONNX files built into the image and pinned by SHA-256.
OWLv2 is asked for words; their numbers (prompts.npy) were worked out once,
so its text half isn't needed here. A table of our own (table.npz), learned
from free logos only, turns SigLIP 2's 768 numbers into 256 that tell logos
apart better.

  POST /v1/logos   the image's bytes (JPEG, PNG, WebP, BMP or TIFF)
  GET  /healthz

Query parameters of /v1/logos:
  min_score      the finder's confidence (0.06)
  max_places     places kept per picture, the surest first (8)
  min_place_px   a place's short side at full size, in pixels (12)
  crop_side      the crops' longer side at most, in pixels (256)

The answer gives every kept place's box (full-size pixels), score,
fingerprint (L2-normalised: cosine similarity is a dot product) and crop
(base64 JPEG).

Nothing is stored and nothing about an image is logged.
"""

import base64
import json
import math
import os
import queue
import signal
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

MAX_BYTES = int(os.environ.get("LOGOS_MAX_BYTES", str(32 << 20)))
MAX_PIXELS = int(os.environ.get("LOGOS_MAX_PIXELS", "40000000"))
# OpenCV refuses to decode larger images (before allocating them).
os.environ.setdefault("OPENCV_IO_MAX_IMAGE_PIXELS", str(MAX_PIXELS))
# onnxruntime sends usage events to Microsoft unless told not to.
os.environ["ORT_DISABLE_TELEMETRY"] = "1"

import cv2  # noqa: E402
import numpy as np  # noqa: E402

FINDER = "owlv2-base-patch16-ensemble-int8"
FINDER_SIDE = 960
FINDER_MEAN = np.array([0.48145466, 0.4578275, 0.40821073], np.float32)
FINDER_STD = np.array([0.26862954, 0.26130258, 0.27577711], np.float32)
PRINTER = "siglip2-base-patch16-224"
PRINTER_SIDE = 224
# Two boxes that share more than this are one place.
SAME_PLACE = 0.5
# The crop is this much wider than the box, on each side.
MARGIN = 0.03

# name: (kind, default, lowest, highest)
PARAMS = {
    "min_score": (float, 0.06, 0.001, 1.0),
    "max_places": (int, 8, 1, 100),
    "min_place_px": (int, 12, 4, 10000),
    "crop_side": (int, 256, 32, 1024),
}


class BadRequest(Exception):
    pass


def parse_params(query):
    """The settings from a query string, with defaults; BadRequest names the
    first wrong one."""
    got = parse_qs(query, keep_blank_values=True)
    out = {}
    for name, (kind, default, lo, hi) in PARAMS.items():
        values = got.pop(name, None)
        if not values:
            out[name] = default
            continue
        try:
            v = kind(values[-1])
        except ValueError:
            raise BadRequest(f"{name}: not a number") from None
        if isinstance(v, float) and not math.isfinite(v) or not lo <= v <= hi:
            raise BadRequest(f"{name}: want {lo} to {hi}")
        out[name] = v
    if got:
        raise BadRequest("unknown parameter " + sorted(got)[0])
    return out


def fit(img, side, fill, middle):
    """The image inside a square of side pixels, its shape kept, the rest
    filled: in the middle, or at the top left."""
    h, w = img.shape[:2]
    k = side / max(h, w)
    small = cv2.resize(img, (max(1, round(w * k)), max(1, round(h * k))),
                       interpolation=cv2.INTER_AREA if k < 1 else cv2.INTER_CUBIC)
    out = np.empty((side, side, 3), np.float32)
    out[:] = fill
    y = (side - small.shape[0]) // 2 if middle else 0
    x = (side - small.shape[1]) // 2 if middle else 0
    out[y:y + small.shape[0], x:x + small.shape[1]] = small
    return out


def tensor(square, mean, std):
    """An OpenCV square (BGR, 0 to 255) as a network's input."""
    return ((square[:, :, ::-1] / 255 - mean) / std).transpose(2, 0, 1)[None].astype(np.float32)


def distinct(boxes, scores, min_score, most):
    """The indexes of the surest boxes that aren't the same place."""
    keep = []
    for i in np.argsort(-scores, kind="stable"):
        if scores[i] < min_score or len(keep) == most:
            break
        a = boxes[i]
        for j in keep:
            b = boxes[j]
            both = max(0.0, min(a[2], b[2]) - max(a[0], b[0])) * max(0.0, min(a[3], b[3]) - max(a[1], b[1]))
            either = (a[2] - a[0]) * (a[3] - a[1]) + (b[2] - b[0]) * (b[3] - b[1]) - both
            if both > SAME_PLACE * either:
                break
        else:
            keep.append(int(i))
    return keep


class Models:
    """The two networks, the words' numbers and our own table."""

    def __init__(self, finder, printer, prompts, table, threads):
        import onnxruntime as ort

        def load(path):
            o = ort.SessionOptions()
            o.intra_op_num_threads = threads
            o.inter_op_num_threads = 1
            o.log_severity_level = 3
            # Without its own pool the memory goes back after each picture:
            # 2.1 GB at the fullest in place of 3.5, as fast.
            o.enable_cpu_mem_arena = False
            return ort.InferenceSession(path, o, providers=["CPUExecutionProvider"])

        self.finder, self.printer = load(finder), load(printer)
        self.prompts = np.load(prompts, allow_pickle=False)
        self.table, self.embedder = None, PRINTER
        if table:
            with np.load(table, allow_pickle=False) as t:
                self.table = (t["mean"].astype(np.float32), t["table"].astype(np.float32))
                self.embedder = PRINTER + "+" + str(t["name"])

    def find(self, img):
        """Every box the finder has (left, top, right, bottom, in pixels) and
        its best score over the words."""
        x = tensor(fit(img, FINDER_SIDE, 127.5, False), FINDER_MEAN, FINDER_STD)
        boxes, classes, shift, scale = self.finder.run(
            ["pred_boxes", "image_class_embeds", "logit_shift", "logit_scale"], {"pixel_values": x})
        c = classes[0]
        c = c / (np.linalg.norm(c, axis=1, keepdims=True) + 1e-6)
        scores = 1 / (1 + np.exp(-((c @ self.prompts.T + shift[0]) * scale[0]).max(1)))
        b = boxes[0]
        corners = np.concatenate([b[:, :2] - b[:, 2:] / 2, b[:, :2] + b[:, 2:] / 2], 1)
        return corners * max(img.shape[:2]), scores

    def fingerprint(self, crop):
        fill = np.median(crop.reshape(-1, 3), 0)
        v = self.printer.run(["pooler_output"], {"pixel_values": tensor(fit(crop, PRINTER_SIDE, fill, True), 0.5, 0.5)})[0][0]
        v = v / np.linalg.norm(v)
        if self.table is not None:
            v = self.table[1] @ (v - self.table[0])
            v = v / np.linalg.norm(v)
        return v


def analyse(img, p, models):
    """The places of a decoded BGR image, under the settings p."""
    t0 = time.perf_counter()
    h, w = img.shape[:2]
    boxes, scores = models.find(img)
    boxes = np.clip(boxes, 0, [w, h, w, h])
    big = np.minimum(boxes[:, 2] - boxes[:, 0], boxes[:, 3] - boxes[:, 1]) >= p["min_place_px"]
    boxes, scores = boxes[big], scores[big]
    keep = distinct(boxes, scores, p["min_score"], p["max_places"])
    t1 = time.perf_counter()
    places = []
    for i in keep:
        x0, y0, x1, y1 = (float(v) for v in boxes[i])
        mx, my = MARGIN * (x1 - x0), MARGIN * (y1 - y0)
        crop = img[max(0, int(y0 - my)):min(h, int(y1 + my) + 1), max(0, int(x0 - mx)):min(w, int(x1 + mx) + 1)]
        v = models.fingerprint(crop)
        if not np.isfinite(v).all():
            raise RuntimeError("a fingerprint isn't a number")
        k = min(1.0, p["crop_side"] / max(crop.shape[:2]))
        if k < 1:
            crop = cv2.resize(crop, (max(1, round(crop.shape[1] * k)), max(1, round(crop.shape[0] * k))), interpolation=cv2.INTER_AREA)
        ok, jpeg = cv2.imencode(".jpg", crop, [cv2.IMWRITE_JPEG_QUALITY, 88])
        if not ok:
            raise RuntimeError("crop not encoded")
        places.append({
            "box": [round(x0, 1), round(y0, 1), round(x1 - x0, 1), round(y1 - y0, 1)],
            "score": round(float(scores[i]), 4),
            "vector": [round(float(x), 6) for x in v],
            "crop": base64.b64encode(jpeg.tobytes()).decode("ascii"),
        })
    t2 = time.perf_counter()
    return {
        "finder": FINDER,
        "embedder": models.embedder,
        "width": w,
        "height": h,
        "places": places,
        "ms": {"find": round((t1 - t0) * 1000, 1), "embed": round((t2 - t1) * 1000, 1)},
    }


def decode(body):
    """A BGR image (EXIF orientation applied), or None when OpenCV can't
    read it or it is larger than MAX_PIXELS."""
    if not body:
        return None
    try:
        img = cv2.imdecode(np.frombuffer(body, np.uint8), cv2.IMREAD_COLOR)
    except cv2.error:
        return None
    if img is None or img.size == 0 or img.shape[0] * img.shape[1] > MAX_PIXELS:
        return None
    return img


class Pool:
    """Workers' models, lent one request at a time."""

    def __init__(self, make, n):
        self.free = queue.Queue()
        for _ in range(n):
            self.free.put(make())

    def run(self, fn):
        m = self.free.get()
        try:
            return fn(m)
        finally:
            self.free.put(m)


def make_handler(pool, embedder):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"
        server_version = "sb-analysis-logos"

        def log_message(self, fmt, *args):  # no request log: nothing about an image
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
            if urlparse(self.path).path == "/healthz":
                self.send_json(200, {"status": "ok", "finder": FINDER, "embedder": embedder})
            else:
                self.fail(404, "not found")

        def do_POST(self):
            url = urlparse(self.path)
            if url.path != "/v1/logos":
                return self.fail(404, "not found")
            length = self.headers.get("Content-Length")
            if length is None or not length.isdigit():
                return self.fail(411, "Content-Length required")
            if int(length) > MAX_BYTES:
                return self.fail(413, f"larger than {MAX_BYTES} bytes")
            try:
                p = parse_params(url.query)
            except BadRequest as e:
                return self.fail(400, str(e))
            img = decode(self.rfile.read(int(length)))
            if img is None:
                return self.fail(415, f"not an image OpenCV reads, or larger than {MAX_PIXELS} pixels")
            try:
                out = pool.run(lambda m: analyse(img, p, m))
            except Exception as e:  # noqa: BLE001 - the caller retries
                print(f"logos: {type(e).__name__}: {e}", file=sys.stderr, flush=True)
                return self.fail(500, "analysis failed")
            self.send_json(200, out)

    return Handler


def main():
    here = os.path.dirname(os.path.abspath(__file__))
    workers, threads = int(os.environ.get("LOGOS_WORKERS", "1")), int(os.environ.get("LOGOS_THREADS", "1"))
    # An empty LOGOS_TABLE leaves our own table out.
    files = (os.environ.get("LOGOS_FINDER", "/models/owlv2-vision-int8.onnx"), os.environ.get("LOGOS_PRINTER", "/models/siglip2-vision.onnx"),
             os.path.join(here, "prompts.npy"), os.environ.get("LOGOS_TABLE", os.path.join(here, "table.npz")))
    cv2.setNumThreads(threads)
    models = [Models(*files, threads) for _ in range(workers)]
    embedder = models[0].embedder
    pool = Pool(models.pop, workers)
    srv = ThreadingHTTPServer((os.environ.get("LOGOS_HOST", "0.0.0.0"), int(os.environ.get("LOGOS_PORT", "8080"))), make_handler(pool, embedder))
    srv.daemon_threads = True

    def stop(*_):
        threading.Thread(target=srv.shutdown, daemon=True).start()

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    print(f"logos: {FINDER} and {embedder} loaded, {workers} worker(s) of {threads} thread(s), port {srv.server_address[1]}", flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()
