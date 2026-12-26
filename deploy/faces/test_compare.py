"""Tests of the comparison's server with stand-in models (no real model).

  python3 -m unittest -v test_compare     (from deploy/faces)
"""

import base64
import http.client
import json
import os
import tempfile
import threading
import unittest
from http.server import ThreadingHTTPServer

import cv2
import numpy as np

import compare
import server

# A network made by hand (120 bytes, no weights): the mean of each colour.
COLOUR_MEANS = base64.b64decode(
    "CAY6bgoZCgF4EgFwIhFHbG9iYWxBdmVyYWdlUG9vbAocCgFwEgF5IgdGbGF0dGVuKgsKBGF4aXMYAaABAhIBZ1ob"
    "CgF4EhYKFAgBEhAKAggBCgIIAwoCCHAKAghwYhMKAXkSDgoMCAESCAoCCAEKAggDQgQKABAL")


class Halves:
    """The brightness of the crop's left and right half: not the same for
    its mirror image."""

    def __init__(self, path):
        self.calls = 0

    def embed(self, crop):
        self.calls += 1
        return np.array([crop[:, :56].mean(), crop[:, 56:].mean(), 0], np.float32)


class Broken(Halves):
    def embed(self, crop):
        return np.zeros(3, np.float32)


def crop(left, right):
    img = np.zeros((112, 112, 3), np.uint8)
    img[:, :56], img[:, 56:] = left, right
    return img


SPECS = [{"name": "a", "kind": "halves", "file": "", "mirror": True}, {"name": "b", "kind": "halves", "file": ""}]


class ModelsTest(unittest.TestCase):
    def test_mirror(self):
        m = compare.Models(SPECS, {"halves": Halves})
        self.assertEqual(m.names(), ["a", "a+mirror", "b"])
        out = m.vectors(crop(30, 40), m.names())
        np.testing.assert_allclose(out["vectors"]["a"], [0.6, 0.8, 0], atol=1e-4)
        # Both halves the same once its mirror image is added.
        np.testing.assert_allclose(out["vectors"]["a+mirror"], [0.7071, 0.7071, 0], atol=1e-3)
        self.assertEqual(set(out["ms"]), {"a", "a+mirror", "b"})
        self.assertGreaterEqual(out["ms"]["a+mirror"], out["ms"]["a"])

    def test_only_what_is_asked(self):
        m = compare.Models(SPECS, {"halves": Halves})
        self.assertEqual(set(m.vectors(crop(1, 2), ["b"])["vectors"]), {"b"})
        self.assertEqual(m.models[0][1].calls, 0)
        self.assertEqual(set(m.vectors(crop(1, 2), ["a+mirror"])["vectors"]), {"a+mirror"})

    def test_no_vector(self):
        m = compare.Models(SPECS[1:], {"halves": Broken})
        with self.assertRaises(RuntimeError):
            m.vectors(crop(1, 2), ["b"])

    def test_arcface_input(self):
        """Each value (v - 127.5) / 127.5; red first unless the model's own
        order is blue first."""
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "means.onnx")
            with open(path, "wb") as f:
                f.write(COLOUR_MEANS)
            img = np.zeros((112, 112, 3), np.uint8)
            img[:] = (0, 127, 255)  # blue, green, red
            spec = {"name": "m", "kind": "arcface", "file": path}
            got = [compare.Models([s]).models[0][1].embed(img) for s in (spec, spec | {"order": "bgr"})]
            for kind, order in (("arcface", "gbr"), ("sface", "bgr")):
                with self.assertRaises(ValueError):
                    compare.Models([spec | {"kind": kind, "order": order}])
        np.testing.assert_allclose(got[0], [1, (127 - 127.5) / 127.5, -1], atol=1e-4)
        np.testing.assert_allclose(got[1], [-1, (127 - 127.5) / 127.5, 1], atol=1e-4)

    def test_list(self):
        """Each model says its kind, licence and source."""
        with open(os.path.join(os.path.dirname(os.path.abspath(compare.__file__)), "models.json"), encoding="utf-8") as f:
            specs = json.load(f)["models"]
        self.assertEqual(specs[0]["name"], server.EMBEDDER)  # today's first
        self.assertEqual(len({s["name"] for s in specs}), len(specs))
        for s in specs:
            self.assertIn(s["kind"], compare.KINDS)
            self.assertTrue(s["file"].startswith("/models/") and s["licence"] and s["source"].startswith("https://"), s)


class ServerTest(unittest.TestCase):
    def setUp(self):
        models = compare.Models(SPECS, {"halves": Halves})
        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), compare.make_handler(server.Pool(lambda: models, 1), models.names()))
        self.srv.daemon_threads = True
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()

    def tearDown(self):
        self.srv.shutdown()
        self.srv.server_close()

    def call(self, method, path, body=None):
        c = http.client.HTTPConnection("127.0.0.1", self.srv.server_address[1], timeout=10)
        try:
            c.request(method, path, body)
            r = c.getresponse()
            return r.status, json.loads(r.read())
        finally:
            c.close()

    def test_vectors(self):
        self.assertEqual(self.call("GET", "/healthz"), (200, {"status": "ok", "models": ["a", "a+mirror", "b"]}))
        body = cv2.imencode(".jpg", crop(30, 40))[1].tobytes()
        status, out = self.call("POST", "/v1/vectors", body)
        self.assertEqual((status, set(out["vectors"])), (200, {"a", "a+mirror", "b"}))
        status, out = self.call("POST", "/v1/vectors?models=b", body)
        self.assertEqual((status, set(out["vectors"])), (200, {"b"}))

    def test_refused(self):
        big = cv2.imencode(".jpg", np.zeros((200, 200, 3), np.uint8))[1].tobytes()
        self.assertEqual(self.call("POST", "/v1/vectors", b"no image")[0], 415)
        self.assertEqual(self.call("POST", "/v1/vectors", big)[0], 415)
        self.assertEqual(self.call("POST", "/v1/vectors?models=other", b"x")[0], 400)
        self.assertEqual(self.call("POST", "/v1/faces", b"x")[0], 404)
        self.assertEqual(self.call("GET", "/v1/vectors")[0], 404)


if __name__ == "__main__":
    unittest.main()
