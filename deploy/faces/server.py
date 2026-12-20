"""sb-analysis's face server (REQ-028, F1; the owner's D-095).

Finds faces with OpenCV's YuNet and turns each into a 128-number vector with
SFace, on CPU. Both models come from OpenCV's model zoo (YuNet: MIT; SFace:
Apache 2.0) and are built into the image, pinned by SHA-256.

  POST /v1/faces   the image's bytes (JPEG, PNG, WebP, BMP or TIFF)
  GET  /healthz

Query parameters of /v1/faces (the caller's settings, analysis.faces):
  min_face_px    a face's short side at full size, in pixels (40)
  min_score      the detector's confidence (0.8)
  max_yaw        how far a face may be turned: 0 facing the camera, about
                 0.5 in profile (0.45)
  min_sharpness  the variance of the Laplacian of the 112x112 crop (0: off)
  max_faces      faces kept per image, the largest first (30)
  det_max_side   detection runs on a copy whose long side is at most this
                 many pixels (1280); boxes, crops and vectors use the full
                 image
  crop_quality   JPEG quality of the crops (90)

The answer gives every kept face's box and landmarks (full-size pixels),
detection score, pose, sharpness, its vector (L2-normalised: cosine
similarity is a dot product) and its aligned 112x112 crop (base64 JPEG,
ArcFace's 5-point template, so a later model can re-embed the crops), and
counts the faces skipped as too small, turned, over the limit or blurred.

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

MAX_BYTES = int(os.environ.get("FACES_MAX_BYTES", str(32 << 20)))
MAX_PIXELS = int(os.environ.get("FACES_MAX_PIXELS", "40000000"))
# OpenCV refuses to decode larger images (before allocating them).
os.environ.setdefault("OPENCV_IO_MAX_IMAGE_PIXELS", str(MAX_PIXELS))

import cv2  # noqa: E402
import numpy as np  # noqa: E402

DETECTOR = "yunet-2023mar"
EMBEDDER = "sface-2021dec"
DIMS = 128

# name: (kind, default, lowest, highest)
PARAMS = {
    "min_face_px": (int, 40, 1, 10000),
    "min_score": (float, 0.8, 0.0, 1.0),
    "max_yaw": (float, 0.45, 0.0, 10.0),
    "min_sharpness": (float, 0.0, 0.0, 1e9),
    "max_faces": (int, 30, 1, 1000),
    "det_max_side": (int, 1280, 160, 4096),
    "crop_quality": (int, 90, 10, 100),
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


def pose(landmarks):
    """(yaw, roll) from YuNet's 5 landmarks (right eye, left eye, nose tip,
    right and left mouth corners). Yaw: how far the nose sits from the
    middle of the eyes, along the line between them, in eye distances (0
    facing the camera; about 0.5 in profile). Roll: the eye line's angle,
    in degrees."""
    re, le, nose = landmarks[0], landmarks[1], landmarks[2]
    eye = le - re
    dist = float(np.hypot(eye[0], eye[1]))
    if dist < 1.0:
        return math.inf, 0.0
    unit = eye / dist
    yaw = float(np.dot(nose - (re + le) / 2.0, unit)) / dist
    roll = math.degrees(math.atan2(float(eye[1]), float(eye[0])))
    return yaw, roll


def sharpness(crop):
    """The variance of the Laplacian of the crop in grey: low when blurred."""
    grey = cv2.cvtColor(crop, cv2.COLOR_BGR2GRAY)
    return float(cv2.Laplacian(grey, cv2.CV_64F).var())


class Models:
    """One detector and one recognizer; OpenCV's networks are not safe to
    share between threads, so each worker has its own."""

    def __init__(self, yunet, sface):
        self.detector = cv2.FaceDetectorYN.create(yunet, "", (320, 320), 0.8, 0.3, 5000)
        self.recognizer = cv2.FaceRecognizerSF.create(sface, "")

    def detect(self, img, min_score):
        """Rows of 15: box (x, y, w, h), 5 landmarks (x, y), score."""
        h, w = img.shape[:2]
        self.detector.setInputSize((w, h))
        self.detector.setScoreThreshold(min_score)
        _, faces = self.detector.detect(img)
        if faces is None:
            return np.zeros((0, 15), np.float32)
        return faces

    def align(self, img, row):
        return self.recognizer.alignCrop(img, row)

    def embed(self, crop):
        return self.recognizer.feature(crop)


def analyse(img, p, models):
    """The faces of a decoded BGR image, under the settings p."""
    t0 = time.perf_counter()
    h, w = img.shape[:2]
    scale = min(1.0, p["det_max_side"] / max(h, w))
    small = img
    if scale < 1.0:
        small = cv2.resize(img, (max(1, round(w * scale)), max(1, round(h * scale))), interpolation=cv2.INTER_AREA)
    rows = np.array(models.detect(small, p["min_score"]), np.float32).reshape(-1, 15)
    rows[:, :14] /= scale
    # The largest first: the limit keeps the clearest faces.
    rows = rows[np.argsort(-(rows[:, 2] * rows[:, 3]), kind="stable")]
    t1 = time.perf_counter()

    skipped = {"small": 0, "turned": 0, "over_limit": 0, "blurred": 0}
    faces = []
    for row in rows:
        x, y, fw, fh = (float(v) for v in row[:4])
        landmarks = row[4:14].reshape(5, 2)
        if min(fw, fh) < p["min_face_px"]:
            skipped["small"] += 1
            continue
        yaw, roll = pose(landmarks)
        if not abs(yaw) <= p["max_yaw"]:
            skipped["turned"] += 1
            continue
        if len(faces) >= p["max_faces"]:
            skipped["over_limit"] += 1
            continue
        crop = models.align(img, row)
        sharp = sharpness(crop)
        if sharp < p["min_sharpness"]:
            skipped["blurred"] += 1
            continue
        vec = np.asarray(models.embed(crop), np.float32).reshape(-1)
        norm = float(np.linalg.norm(vec))
        if vec.size != DIMS or not norm > 0:
            raise RuntimeError(f"embedder gave {vec.size} values (norm {norm})")
        ok, jpeg = cv2.imencode(".jpg", crop, [cv2.IMWRITE_JPEG_QUALITY, p["crop_quality"]])
        if not ok:
            raise RuntimeError("crop not encoded")
        faces.append({
            "box": [round(x, 1), round(y, 1), round(fw, 1), round(fh, 1)],
            "landmarks": [[round(float(a), 1), round(float(b), 1)] for a, b in landmarks],
            "score": round(float(row[14]), 4),
            "yaw": round(yaw, 4),
            "roll": round(roll, 2),
            "sharpness": round(sharp, 2),
            "vector": [round(float(v), 6) for v in vec / norm],
            "crop": base64.b64encode(jpeg.tobytes()).decode("ascii"),
        })
    t2 = time.perf_counter()
    return {
        "detector": DETECTOR,
        "embedder": EMBEDDER,
        "width": w,
        "height": h,
        "found": int(len(rows)),
        "skipped": skipped,
        "faces": faces,
        "ms": {"detect": round((t1 - t0) * 1000, 2), "embed": round((t2 - t1) * 1000, 2)},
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
        server_version = "sb-analysis-faces"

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
                self.send_json(200, {"status": "ok", "detector": DETECTOR, "embedder": EMBEDDER, "dims": DIMS})
            else:
                self.fail(404, "not found")

        def do_POST(self):
            url = urlparse(self.path)
            if url.path != "/v1/faces":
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
            body = self.rfile.read(int(length))
            t0 = time.perf_counter()
            img = decode(body)
            if img is None:
                return self.fail(415, f"not an image OpenCV reads, or larger than {MAX_PIXELS} pixels")
            ms = round((time.perf_counter() - t0) * 1000, 2)
            try:
                out = pool.run(lambda m: analyse(img, p, m))
            except Exception as e:  # noqa: BLE001 - the caller retries
                print(f"faces: {type(e).__name__}: {e}", file=sys.stderr, flush=True)
                return self.fail(500, "analysis failed")
            out["ms"]["decode"] = ms
            self.send_json(200, out)

    return Handler


def main():
    yunet = os.environ.get("FACES_YUNET", "/models/face_detection_yunet_2023mar.onnx")
    sface = os.environ.get("FACES_SFACE", "/models/face_recognition_sface_2021dec.onnx")
    workers = int(os.environ.get("FACES_WORKERS", "1"))
    cv2.setNumThreads(int(os.environ.get("FACES_THREADS", "1")))
    pool = Pool(lambda: Models(yunet, sface), workers)
    srv = ThreadingHTTPServer(("0.0.0.0", int(os.environ.get("FACES_PORT", "8080"))), make_handler(pool))
    srv.daemon_threads = True

    def stop(*_):
        threading.Thread(target=srv.shutdown, daemon=True).start()

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    print(f"faces: {DETECTOR} and {EMBEDDER} loaded, {workers} worker(s), port {srv.server_address[1]}", flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()
