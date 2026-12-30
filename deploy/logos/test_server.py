"""Tests of the logo finder's server with stand-in models (no ONNX files
needed). The real models are checked in CI's images job.

  python3 -m unittest -v test_server     (from deploy/logos)
"""

import base64
import http.client
import json
import os
import threading
import unittest

import cv2
import numpy as np

import server


class Net:
    """A network that gives back what it was told, and keeps what it saw."""

    def __init__(self, out):
        self.out, self.seen = out, []

    def run(self, names, feed):
        self.seen.append(feed["pixel_values"])
        return [self.out[n] for n in names]


def models(boxes, sure, table=None):
    """Boxes as OWLv2 gives them (middle and size, as shares of the longer
    side), each with how sure it is of the first of two words."""
    m = server.Models.__new__(server.Models)
    logit = np.log(np.array(sure) / (1 - np.array(sure)))
    m.prompts = np.eye(2, 512, dtype=np.float32)
    n = len(boxes)
    # Every box looks like the first word exactly; shift and scale make the
    # score out of that.
    m.finder = Net({"pred_boxes": np.array([boxes], np.float32),
                    "image_class_embeds": np.tile(np.eye(1, 512, dtype=np.float32) * 3, (1, n, 1)).reshape(1, n, 512),
                    "logit_shift": (logit - 1).reshape(1, n, 1), "logit_scale": np.ones((1, n, 1))})
    m.printer = Net({"pooler_output": np.arange(1, 769, dtype=np.float32).reshape(1, 768)})
    m.table, m.embedder = table, "stand-in"
    return m


def picture(w=400, h=200):
    img = np.full((h, w, 3), 90, np.uint8)
    img[20:60, 40:120] = (0, 0, 255)
    return img


class Finding(unittest.TestCase):
    def test_boxes_are_in_the_pictures_pixels(self):
        # The square's side is the picture's longer one: 400.
        m = models([[0.2, 0.1, 0.2, 0.1]], [0.5])
        out = server.analyse(picture(), server.parse_params(""), m)
        self.assertEqual((out["width"], out["height"]), (400, 200))
        self.assertEqual([p["box"] for p in out["places"]], [[40.0, 20.0, 80.0, 40.0]])
        self.assertAlmostEqual(out["places"][0]["score"], 0.5, 3)
        seen = m.finder.seen[0]
        self.assertEqual(seen.shape, (1, 3, 960, 960))
        # Red is the first channel there, and below the picture it is grey.
        at = seen[0, :, 96, 192] * server.FINDER_STD + server.FINDER_MEAN
        np.testing.assert_allclose(at, [1, 0, 0], atol=0.01)
        np.testing.assert_allclose(seen[0, :, 900, 192] * server.FINDER_STD + server.FINDER_MEAN, [0.5] * 3, atol=0.01)

    def test_one_place_once_the_surest_first(self):
        m = models([[0.2, 0.1, 0.2, 0.1], [0.21, 0.1, 0.2, 0.1], [0.7, 0.3, 0.1, 0.1], [0.5, 0.2, 0.01, 0.2], [0.9, 0.2, 0.1, 0.1]],
                   [0.3, 0.4, 0.6, 0.9, 0.05])
        out = server.analyse(picture(), server.parse_params(""), m)
        # The second is the first again, the fourth too narrow, the last unsure.
        self.assertEqual([p["score"] for p in out["places"]], [0.6, 0.4])
        out = server.analyse(picture(), server.parse_params("max_places=1"), m)
        self.assertEqual([p["score"] for p in out["places"]], [0.6])

    def test_a_box_past_the_edge(self):
        m = models([[0.98, 0.48, 0.2, 0.2]], [0.5])
        out = server.analyse(picture(), server.parse_params(""), m)
        self.assertEqual([p["box"] for p in out["places"]], [[352.0, 152.0, 48.0, 48.0]])

    def test_nothing(self):
        out = server.analyse(picture(), server.parse_params(""), models([[0.5, 0.5, 0.1, 0.1]], [0.01]))
        self.assertEqual(out["places"], [])


class Fingerprints(unittest.TestCase):
    def test_length_one_with_and_without_our_table(self):
        m = models([[0.2, 0.1, 0.2, 0.1]], [0.5])
        v = server.analyse(picture(), server.parse_params(""), m)["places"][0]["vector"]
        self.assertEqual(len(v), 768)
        self.assertAlmostEqual(float(np.linalg.norm(v)), 1, 3)
        self.assertEqual(m.printer.seen[0].shape, (1, 3, 224, 224))
        m.table = (np.zeros(768, np.float32), np.eye(256, 768, dtype=np.float32))
        v = server.analyse(picture(), server.parse_params(""), m)["places"][0]["vector"]
        self.assertEqual(len(v), 256)
        self.assertAlmostEqual(float(np.linalg.norm(v)), 1, 3)

    def test_the_crop(self):
        m = models([[0.2, 0.1, 0.2, 0.1]], [0.5])
        p = server.analyse(picture(), server.parse_params("crop_side=50"), m)["places"][0]
        crop = cv2.imdecode(np.frombuffer(base64.b64decode(p["crop"]), np.uint8), cv2.IMREAD_COLOR)
        self.assertEqual(max(crop.shape[:2]), 50)
        self.assertGreater(int(crop[12, 25, 2]), 200)  # red

    def test_the_files_beside_the_server(self):
        here = os.path.dirname(os.path.abspath(server.__file__))
        p = np.load(os.path.join(here, "prompts.npy"), allow_pickle=False)
        self.assertEqual(p.shape, (5, 512))
        np.testing.assert_allclose(np.linalg.norm(p, axis=1), 1, atol=1e-3)
        with np.load(os.path.join(here, "table.npz"), allow_pickle=False) as t:
            self.assertEqual((t["table"].shape, t["mean"].shape, str(t["name"])), ((256, 768), (768,), "cc0-1"))


class Settings(unittest.TestCase):
    def test_wrong_ones_are_named(self):
        for q in ("min_score=nan", "min_score=2", "max_places=0", "max_places=x", "crop=1"):
            with self.assertRaises(server.BadRequest) as e:
                server.parse_params(q)
            self.assertIn(q.split("=")[0], str(e.exception))


class Http(unittest.TestCase):
    def setUp(self):
        made = [models([[0.2, 0.1, 0.2, 0.1]], [0.5])]
        self.srv = server.ThreadingHTTPServer(("127.0.0.1", 0), server.make_handler(server.Pool(made.pop, 1), "stand-in"))
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()

    def tearDown(self):
        self.srv.shutdown()
        self.srv.server_close()

    def ask(self, method, path, body=None):
        c = http.client.HTTPConnection(*self.srv.server_address, timeout=10)
        c.request(method, path, body)
        r = c.getresponse()
        out = r.status, json.loads(r.read())
        c.close()
        return out

    def test_answers(self):
        self.assertEqual(self.ask("GET", "/healthz"), (200, {"status": "ok", "finder": server.FINDER, "embedder": "stand-in"}))
        status, out = self.ask("POST", "/v1/logos", cv2.imencode(".png", picture())[1].tobytes())
        self.assertEqual((status, len(out["places"])), (200, 1))
        self.assertEqual(self.ask("POST", "/v1/logos", b"not a picture")[0], 415)
        self.assertEqual(self.ask("POST", "/v1/logos?min_score=9", b"x")[0], 400)
        self.assertEqual(self.ask("POST", "/v1/faces", b"x")[0], 404)


if __name__ == "__main__":
    unittest.main()
