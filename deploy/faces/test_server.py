"""Tests of the face server with stand-in models (no ONNX files needed).

The real models are checked in CI's images job: the built image finds the
face in a public-domain portrait (internal/faces, SB_TEST_FACES_URL).

  python3 -m unittest -v test_server     (from deploy/faces)
"""

import base64
import http.client
import json
import math
import threading
import unittest

import cv2
import numpy as np

import server


def row(x, y, w, h, score=0.95, yaw=0.0):
    """A detection: box, landmarks of a face facing the camera (the nose
    moved sideways by yaw eye distances), score."""
    re = (x + 0.3 * w, y + 0.4 * h)
    le = (x + 0.7 * w, y + 0.4 * h)
    nose = (x + 0.5 * w + yaw * 0.4 * w, y + 0.6 * h)
    rm = (x + 0.35 * w, y + 0.8 * h)
    lm = (x + 0.65 * w, y + 0.8 * h)
    return [x, y, w, h, *re, *le, *nose, *rm, *lm, score]


class FakeModels:
    """Detections given in full-size pixels; the detector sees them at the
    size it is given."""

    def __init__(self, rows, full_width):
        self.rows = np.array(rows, np.float32).reshape(-1, 15)
        self.full_width = full_width
        self.seen = None

    def detect(self, img, min_score):
        self.seen = img.shape
        k = img.shape[1] / self.full_width
        out = self.rows.copy()
        out[:, :14] *= k
        return out[out[:, 14] >= min_score]

    def align(self, img, row):
        x, y, w, h = (int(v) for v in row[:4])
        return cv2.resize(img[y:y + h, x:x + w], (112, 112))

    def embed(self, crop):
        v = np.arange(1, 129, dtype=np.float32).reshape(1, 128)
        return v * (1.0 + float(crop.mean()) / 255.0)


def image(w, h):
    """A noisy picture (sharp everywhere) with a flat grey square at the
    top left (blurred)."""
    rng = np.random.default_rng(1)
    img = rng.integers(0, 256, (h, w, 3), dtype=np.uint8)
    img[0:200, 0:200] = 128
    return img


class ParamsTest(unittest.TestCase):
    def test_defaults(self):
        p = server.parse_params("")
        self.assertEqual(p["min_face_px"], 40)
        self.assertEqual(p["max_faces"], 30)
        self.assertEqual(p["det_max_side"], 1280)

    def test_given(self):
        p = server.parse_params("min_face_px=60&min_score=0.7&max_faces=5")
        self.assertEqual((p["min_face_px"], p["min_score"], p["max_faces"]), (60, 0.7, 5))

    def test_refused(self):
        for q in ["min_score=2", "min_score=nan", "max_faces=0", "min_face_px=x", "colour=1", "det_max_side=99999"]:
            with self.assertRaises(server.BadRequest, msg=q):
                server.parse_params(q)


class PoseTest(unittest.TestCase):
    def test_facing(self):
        lm = np.array(row(0, 0, 100, 100)[4:14], np.float32).reshape(5, 2)
        yaw, roll = server.pose(lm)
        self.assertAlmostEqual(yaw, 0.0, places=5)
        self.assertAlmostEqual(roll, 0.0, places=5)

    def test_turned(self):
        lm = np.array(row(0, 0, 100, 100, yaw=0.5)[4:14], np.float32).reshape(5, 2)
        self.assertAlmostEqual(server.pose(lm)[0], 0.5, places=4)

    def test_eyes_together(self):
        lm = np.zeros((5, 2), np.float32)
        self.assertTrue(math.isinf(server.pose(lm)[0]))


class AnalyseTest(unittest.TestCase):
    def test_kept_and_skipped(self):
        img = image(2000, 1000)
        rows = [
            row(300, 300, 400, 400),            # kept, the largest
            row(900, 300, 200, 200),            # kept
            row(1300, 300, 30, 30),             # too small
            row(1500, 300, 200, 200, yaw=0.8),  # turned
            row(1800, 300, 100, 100),           # over the limit (2)
            row(0, 0, 150, 150),                # flat, but over the limit first
        ]
        m = FakeModels(rows, 2000)
        p = server.parse_params("max_faces=2&min_sharpness=50")
        out = server.analyse(img, p, m)
        # Detection on a copy with a long side of 1280 px.
        self.assertEqual(m.seen[:2], (640, 1280))
        self.assertEqual((out["width"], out["height"], out["found"]), (2000, 1000, 6))
        # The limit is checked before the crop (no crop, no sharpness).
        self.assertEqual(out["skipped"], {"small": 1, "turned": 1, "over_limit": 2, "blurred": 0})
        self.assertEqual(len(out["faces"]), 2)
        a, b = out["faces"]
        # Boxes back in full-size pixels, the largest first.
        for got, want in zip(a["box"], [300, 300, 400, 400]):
            self.assertAlmostEqual(got, want, delta=1)
        self.assertGreater(a["box"][2], b["box"][2])
        for f in out["faces"]:
            v = np.array(f["vector"])
            self.assertEqual(v.size, 128)
            self.assertAlmostEqual(float(np.linalg.norm(v)), 1.0, places=4)
            crop = cv2.imdecode(np.frombuffer(base64.b64decode(f["crop"]), np.uint8), cv2.IMREAD_COLOR)
            self.assertEqual(crop.shape, (112, 112, 3))
            self.assertEqual(len(f["landmarks"]), 5)

    def test_blurred(self):
        img = image(1000, 1000)
        m = FakeModels([row(0, 0, 150, 150), row(400, 400, 150, 150)], 1000)
        out = server.analyse(img, server.parse_params("min_sharpness=50"), m)
        self.assertEqual(out["skipped"]["blurred"], 1)
        self.assertEqual(len(out["faces"]), 1)

    def test_score_floor(self):
        m = FakeModels([row(100, 100, 200, 200, score=0.7)], 1000)
        out = server.analyse(image(1000, 1000), server.parse_params("min_score=0.8"), m)
        self.assertEqual((out["found"], len(out["faces"])), (0, 0))

    def test_no_faces(self):
        out = server.analyse(image(500, 400), server.parse_params(""), FakeModels([], 500))
        self.assertEqual((out["found"], out["faces"]), (0, []))


class HTTPTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        rows = [row(100, 100, 300, 300)]
        pool = server.Pool(lambda: FakeModels(rows, 800), 2)
        cls.srv = server.ThreadingHTTPServer(("127.0.0.1", 0), server.make_handler(pool))
        cls.thread = threading.Thread(target=cls.srv.serve_forever, daemon=True)
        cls.thread.start()

    @classmethod
    def tearDownClass(cls):
        cls.srv.shutdown()

    def call(self, method, path, body=None, headers=None):
        c = http.client.HTTPConnection("127.0.0.1", self.srv.server_address[1], timeout=10)
        c.request(method, path, body=body, headers=headers or {})
        r = c.getresponse()
        out = r.status, json.loads(r.read() or b"{}")
        c.close()
        return out

    def test_health(self):
        status, body = self.call("GET", "/healthz")
        self.assertEqual((status, body["detector"], body["embedder"], body["dims"]), (200, "yunet-2023mar", "sface-2021dec", 128))

    def test_faces(self):
        ok, png = cv2.imencode(".png", image(800, 600))
        status, body = self.call("POST", "/v1/faces?min_face_px=50", png.tobytes(), {"Content-Type": "image/png"})
        self.assertEqual(status, 200, body)
        self.assertEqual((body["width"], body["height"], len(body["faces"])), (800, 600, 1))
        self.assertIn("decode", body["ms"])

    def test_not_an_image(self):
        status, body = self.call("POST", "/v1/faces", b"not an image")
        self.assertEqual(status, 415, body)

    def test_empty(self):
        status, _ = self.call("POST", "/v1/faces", b"")
        self.assertEqual(status, 415)

    def test_bad_parameter(self):
        ok, png = cv2.imencode(".png", image(100, 100))
        status, body = self.call("POST", "/v1/faces?max_faces=-1", png.tobytes())
        self.assertEqual(status, 400)
        self.assertIn("max_faces", body["error"])

    def test_too_large(self):
        status, _ = self.call("POST", "/v1/faces", b"x", {"Content-Length": str(server.MAX_BYTES + 1)})
        self.assertEqual(status, 413)

    def test_unknown_path(self):
        self.assertEqual(self.call("GET", "/v1/faces")[0], 404)
        self.assertEqual(self.call("POST", "/elsewhere", b"x")[0], 404)


if __name__ == "__main__":
    unittest.main()
