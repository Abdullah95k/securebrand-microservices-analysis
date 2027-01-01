"""sb-analysis's reader of the writing in pictures (docs/runbooks/analysis.md,
"Text in pictures: a small reader of our own").

Finds the lines of writing in a picture and reads them, on CPU, with
PaddlePaddle's PP-OCR models (Apache 2.0), as ONNX files built into the image
and pinned by SHA-256: one model finds the lines, one reads Arabic, one reads
Latin letters and digits. A line goes to both readers, and a line with both is
put together from what each of them sees at its place.

  POST /v1/text   the image's bytes (JPEG, PNG, WebP, BMP or TIFF)
  GET  /healthz

The answer names the reader and gives the lines in reading order, each with its
text, how sure the reader is (0 to 1) and the corners of its place (full-size
pixels), and "text", all lines together.

Nothing is stored and nothing about an image is logged.
"""

import json
import os
import queue
import re
import signal
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse

MAX_BYTES = int(os.environ.get("OCR_MAX_BYTES", str(32 << 20)))
MAX_PIXELS = int(os.environ.get("OCR_MAX_PIXELS", "40000000"))
# OpenCV refuses to decode larger images (before allocating them).
os.environ.setdefault("OPENCV_IO_MAX_IMAGE_PIXELS", str(MAX_PIXELS))
# onnxruntime sends usage events to Microsoft unless told not to.
os.environ["ORT_DISABLE_TELEMETRY"] = "1"

import cv2  # noqa: E402
import numpy as np  # noqa: E402

# The models' name in every answer, and with it in the trial's tables.
READER = os.environ.get("OCR_READER", "pp-ocrv5")
# The finder looks at the picture with its longer side at most this long.
FINDER_SIDE = int(os.environ.get("OCR_SIDE", "1280"))
FINDER_MEAN = np.array([0.485, 0.456, 0.406], np.float32)
FINDER_STD = np.array([0.229, 0.224, 0.225], np.float32)
# The finder's own settings (its inference.yml): a pixel counts as writing
# above the first, a line is kept above the second, and its place is widened
# by the third, since the finder marks the letters' middle only.
PIXEL, LINE, WIDEN = 0.3, 0.6, 1.5
MOST_LINES = 300
# The readers see a line this high, and at most this wide.
LINE_HEIGHT, LINE_WIDTH = 48, 2400
# What a reader is less sure of than this isn't kept (PP-OCR's own line).
SURE = 0.5
# In an Arabic line a number of the Latin reader counts above the first, a word
# of its above the second, unless the Arabic reader is surer of Arabic letters
# at that place by more than the third (chosen on 48 made-up cards, 1 January
# 2027).
NUMBER, WORD, ARABIC_THERE = 0.6, 0.7, 0.34
# Lines read at once: of similar width.
TOGETHER = 8

ARABIC = re.compile("[\u0600-\u06ff\u0750-\u077f\ufb50-\ufdff\ufe70-\ufeff]")
# A run that is written from left to right inside Arabic: Latin letters and
# digits of both kinds, with what stands between them.
_LTR = "A-Za-z\u00c0-\u024f0-9\u0660-\u0669\u06f0-\u06f9"
LEFT_TO_RIGHT = re.compile(f"[#@+$€£]?[{_LTR}](?:[{_LTR} .,:/\\@_+&'’\u066b\u066c-]*[{_LTR}])?[%°]?")
# The same as the Latin reader sees it, which knows the western digits only.
FOREIGN = re.compile("[#@+$%]?[A-Za-z\u00c0-\u024f0-9](?:[A-Za-z\u00c0-\u024f0-9.,:/\\@_+&'’%-]*[A-Za-z\u00c0-\u024f0-9])?[%°]?")
MIRRORED = str.maketrans("()[]{}<>«»", ")(][}{><»«")


def letters(path):
    """The reader's letters, in the order of its answers, from its
    inference.yml (a YAML list under character_dict; no YAML package here)."""
    out, inside = [], False
    with open(path, encoding="utf-8") as f:
        for line in f:
            line = line.rstrip("\n")
            if not inside:
                inside = line.strip() == "character_dict:"
                continue
            m = re.match(r"\s*- ?(.*)$", line)
            if m is None:
                break
            v = m.group(1)
            if len(v) > 1 and v[0] == v[-1] == "'":
                v = v[1:-1].replace("''", "'")
            elif len(v) > 1 and v[0] == v[-1] == '"':
                v = json.loads(v)
            out.append(v)
    return out


def logical(seen):
    """Arabic as it is stored: the reader gives a line's letters as the eye
    sees them, from left to right."""
    if not ARABIC.search(seen):
        return seen
    out, at = [], 0
    for m in LEFT_TO_RIGHT.finditer(seen):
        out.append(seen[at:m.start()][::-1].translate(MIRRORED))
        out.append(m.group())
        at = m.end()
    out.append(seen[at:][::-1].translate(MIRRORED))
    return "".join(reversed(out)).strip()


def places(seen, scale):
    """The lines' places (four corners each, full-size pixels: top left, top
    right, bottom right, bottom left) in the finder's answer."""
    marked = (seen > PIXEL).astype(np.uint8)
    outlines, _ = cv2.findContours(marked, cv2.RETR_LIST, cv2.CHAIN_APPROX_SIMPLE)
    out = []
    for o in outlines:
        (cx, cy), (w, h), angle = cv2.minAreaRect(o)
        if min(w, h) < 3:
            continue
        x, y, bw, bh = cv2.boundingRect(o)
        inside = np.zeros((bh, bw), np.uint8)
        cv2.fillPoly(inside, [np.round(cv2.boxPoints(((cx - x, cy - y), (w, h), angle))).astype(np.int32)], 1)
        sure = cv2.mean(seen[y:y + bh, x:x + bw], inside)[0]
        if sure < LINE:
            continue
        d = 2 * w * h * WIDEN / (2 * (w + h))
        c = cv2.boxPoints(((cx, cy), (w + d, h + d), angle)) * scale
        # The corners by where they are in the picture.
        c = c[np.argsort(c[:, 0], kind="stable")]
        left, right = c[:2][np.argsort(c[:2, 1])], c[2:][np.argsort(c[2:, 1])]
        out.append((sure, np.array([left[0], right[0], right[1], left[1]], np.float32)))
    out.sort(key=lambda p: -p[0])
    return [c for _, c in out[:MOST_LINES]]


def strip(img, c):
    """The line at the corners c, turned straight, LINE_HEIGHT high."""
    w = max(np.linalg.norm(c[0] - c[1]), np.linalg.norm(c[3] - c[2]))
    h = max(np.linalg.norm(c[0] - c[3]), np.linalg.norm(c[1] - c[2]))
    w, h = max(1, round(float(w))), max(1, round(float(h)))
    to = np.array([[0, 0], [w, 0], [w, h], [0, h]], np.float32)
    line = cv2.warpPerspective(img, cv2.getPerspectiveTransform(c, to), (w, h), flags=cv2.INTER_CUBIC, borderMode=cv2.BORDER_REPLICATE)
    if h >= 1.5 * w:
        line = cv2.rotate(line, cv2.ROTATE_90_COUNTERCLOCKWISE)
        w, h = h, w
    wide = min(LINE_WIDTH, max(8, round(w * LINE_HEIGHT / h)))
    return cv2.resize(line, (wide, LINE_HEIGHT), interpolation=cv2.INTER_AREA if h > LINE_HEIGHT else cv2.INTER_LINEAR)


def in_order(lines):
    """Lines as they are read: from the top, and beside each other from the
    right where the writing is Arabic."""
    rows = []
    for line in sorted(lines, key=lambda a: a["box"][:, 1].mean()):
        y, h = line["box"][:, 1].mean(), np.linalg.norm(line["box"][0] - line["box"][3])
        if rows and abs(y - rows[-1]["y"]) < 0.5 * min(h, rows[-1]["h"]):
            rows[-1]["lines"].append(line)
        else:
            rows.append({"y": y, "h": h, "lines": [line]})
    out = []
    for r in rows:
        arabic = any(ARABIC.search(a["text"]) for a in r["lines"])
        out += sorted(r["lines"], key=lambda a: -a["box"][:, 0].mean() if arabic else a["box"][:, 0].mean())
    return out


class Models:
    """The finder and the two readers, the Arabic one first."""

    def __init__(self, finder, readers, threads):
        import onnxruntime as ort

        def load(path):
            o = ort.SessionOptions()
            o.intra_op_num_threads = threads
            o.inter_op_num_threads = 1
            o.log_severity_level = 3
            # Without its own pool the memory goes back after each picture.
            o.enable_cpu_mem_arena = False
            return ort.InferenceSession(path, o, providers=["CPUExecutionProvider"])

        self.finder = load(finder)
        # Blank first, and a space after the letters: as the readers learnt.
        self.readers = [(load(os.path.join(d, "inference.onnx")), [""] + letters(os.path.join(d, "inference.yml")) + [" "]) for d in readers]

    def find(self, img):
        h, w = img.shape[:2]
        k = min(1.0, FINDER_SIDE / max(h, w))
        sh, sw = (max(32, round(v * k / 32) * 32) for v in (h, w))
        small = cv2.resize(img, (sw, sh), interpolation=cv2.INTER_AREA if k < 1 else cv2.INTER_LINEAR)
        x = ((small.astype(np.float32) / 255 - FINDER_MEAN) / FINDER_STD).transpose(2, 0, 1)[None].astype(np.float32)
        seen = self.finder.run(None, {self.finder.get_inputs()[0].name: x})[0][0, 0]
        return places(seen, np.array([w / sw, h / sh], np.float32))

    def read(self, which, strips):
        """Each line's letters from left to right: each with how sure the
        reader is of it, and where it stands on the strip (pixels)."""
        net, chars = self.readers[which]
        name, out = net.get_inputs()[0].name, [[] for _ in strips]
        by_width = sorted(range(len(strips)), key=lambda i: strips[i].shape[1])
        for at in range(0, len(by_width), TOGETHER):
            some = by_width[at:at + TOGETHER]
            x = np.zeros((len(some), 3, LINE_HEIGHT, max(strips[i].shape[1] for i in some)), np.float32)
            for row, i in enumerate(some):
                x[row, :, :, :strips[i].shape[1]] = (strips[i].astype(np.float32) / 127.5 - 1).transpose(2, 0, 1)
            for row, steps in enumerate(net.run(None, {name: x})[0]):
                best, sure = steps.argmax(1), steps.max(1)
                new = (best != 0) & np.concatenate([[True], best[1:] != best[:-1]])
                out[some[row]] = [(chars[best[i]], float(sure[i]), i * x.shape[3] / len(steps)) for i in np.flatnonzero(new)]
        return out


def mean(line):
    """How sure a reader is of its letters, spaces left out."""
    sure = [p for c, p, _ in line if c != " "]
    return sum(sure) / len(sure) if sure else 0.0


def arabic(line):
    """The Arabic letters of a line, without digits."""
    return [a for a in line if ARABIC.match(a[0]) and not a[0].isdigit()]


def together(ours, other):
    """A line from what the Arabic reader and the Latin one see in it. The
    Arabic one leaves out most western digits and Latin words, and the Latin one
    is often sure of itself on Arabic writing, which it can only misread."""
    if not arabic(ours) or mean(ours) < SURE:
        return max(ours, other, key=mean)
    line = ours
    for m in FOREIGN.finditer("".join(c for c, _, _ in other)):
        run = other[m.start():m.end()]
        number = any(c.isdigit() for c, _, _ in run)
        if mean(run) < (NUMBER if number else WORD) or len(run) < 2 and not number:
            continue
        begin, end = run[0][2], run[-1][2]
        there = [a for a in line if begin <= a[2] <= end]
        if sum(p for _, p, _ in arabic(there)) > ARABIC_THERE * sum(p for _, p, _ in run):
            continue
        before, after = [a for a in line if a[2] < begin], [a for a in line if a[2] > end]
        line = before + [(" ", 1.0, begin)] + run + [(" ", 1.0, end)] + after
    return line


def analyse(img, models):
    """The writing in a decoded BGR image."""
    t0 = time.perf_counter()
    boxes = models.find(img)
    t1 = time.perf_counter()
    strips = [strip(img, c) for c in boxes]
    lines = []
    for c, *both in zip(boxes, models.read(0, strips), models.read(1, strips)):
        line = together(*both)
        sure, text = mean(line), " ".join(logical("".join(a[0] for a in line)).split())
        if text and sure >= SURE:
            lines.append({"text": text, "score": sure, "box": c})
    lines = in_order(lines)
    t2 = time.perf_counter()
    return {
        "width": img.shape[1],
        "height": img.shape[0],
        "reader": READER,
        "text": "\n".join(a["text"] for a in lines),
        "lines": [{"text": a["text"], "score": round(a["score"], 4), "box": [[round(float(v), 1) for v in p] for p in a["box"]]} for a in lines],
        "ms": {"find": round((t1 - t0) * 1000, 1), "read": round((t2 - t1) * 1000, 1)},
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


def make_handler(pool):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"
        server_version = "sb-analysis-ocr"

        def log_message(self, fmt, *args):  # no request log: nothing about an image
            pass

        def send_json(self, status, obj):
            b = json.dumps(obj, separators=(",", ":"), ensure_ascii=False).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Content-Length", str(len(b)))
            self.end_headers()
            self.wfile.write(b)

        def fail(self, status, msg):
            self.close_connection = True
            self.send_json(status, {"error": msg})

        def do_GET(self):
            if urlparse(self.path).path == "/healthz":
                self.send_json(200, {"status": "ok"})
            else:
                self.fail(404, "not found")

        def do_POST(self):
            if urlparse(self.path).path != "/v1/text":
                return self.fail(404, "not found")
            length = self.headers.get("Content-Length")
            if length is None or not length.isdigit():
                return self.fail(411, "Content-Length required")
            if int(length) > MAX_BYTES:
                return self.fail(413, f"larger than {MAX_BYTES} bytes")
            img = decode(self.rfile.read(int(length)))
            if img is None:
                return self.fail(415, f"not an image OpenCV reads, or larger than {MAX_PIXELS} pixels")
            try:
                out = pool.run(lambda m: analyse(img, m))
            except Exception as e:  # noqa: BLE001 - the caller retries
                print(f"ocr: {type(e).__name__}", file=sys.stderr, flush=True)
                return self.fail(500, "reading failed")
            self.send_json(200, out)

    return Handler


def main():
    workers, threads = int(os.environ.get("OCR_WORKERS", "1")), int(os.environ.get("OCR_THREADS", "1"))
    where = os.environ.get("OCR_MODELS", "/models")
    cv2.setNumThreads(threads)
    pool = Pool(lambda: Models(os.path.join(where, "finder.onnx"), [os.path.join(where, d) for d in ("arabic", "latin")], threads), workers)
    srv = ThreadingHTTPServer((os.environ.get("OCR_HOST", "0.0.0.0"), int(os.environ.get("OCR_PORT", "8080"))), make_handler(pool))
    srv.daemon_threads = True

    def stop(*_):
        threading.Thread(target=srv.shutdown, daemon=True).start()

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    print(f"ocr: models loaded, {workers} worker(s) of {threads} thread(s), port {srv.server_address[1]}", flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()
