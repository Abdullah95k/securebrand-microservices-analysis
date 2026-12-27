"""Tests of the vector server with a stand-in model.

  python3 -m unittest test_server
"""

import base64
import http.client
import json
import os
import subprocess
import sys
import threading
import unittest
from http.server import ThreadingHTTPServer

import numpy as np

import server


class Stand:
    """A model whose vector says how long the text was and what it began with."""

    def __init__(self):
        self.shapes = []
        self.broken = None

    def tokens(self, texts):
        return [[0] + [ord(c) for c in t][:server.MAX_TOKENS - 2] + [2] for t in texts]

    map = staticmethod(map)

    def first(self, ids, mask):
        self.shapes.append(ids.shape)
        if self.broken is not None:
            return np.full((len(ids), server.DIMS), self.broken, np.float32)
        out = np.zeros((len(ids), server.DIMS), np.float32)
        out[:, 0] = mask.sum(axis=1)
        out[:, 1] = ids[:, 1]
        # What fills a row up is marked as such, and is the model's <pad>.
        assert np.all((mask == 1) | (ids == 1))
        return out


class QuietTest(unittest.TestCase):
    def test_nothing_sent_out(self):
        """The server tells onnxruntime to send nothing, whoever starts it."""
        env = {k: v for k, v in os.environ.items() if k != "ORT_DISABLE_TELEMETRY"}
        code = "import server, sys; assert 'onnxruntime' not in sys.modules; import os; print(os.environ['ORT_DISABLE_TELEMETRY'])"
        self.assertEqual(subprocess.check_output([sys.executable, "-c", code], env=env, text=True).strip(), "1")


class RunsTest(unittest.TestCase):
    def test_runs(self):
        self.assertEqual(server.runs([5, 100, 6, 90, 4], 200), [[4, 0, 2], [3, 1]])
        self.assertEqual(server.runs([300, 10], 200), [[1], [0]])  # one alone may be longer
        self.assertEqual(server.runs([], 200), [])


class EmbedTest(unittest.TestCase):
    def test_order_and_length(self):
        m = Stand()
        texts = ["b" * 50, "a", "c" * 20, "d" * 50]
        vecs = server.embed(m, texts, run_tokens=60)
        self.assertEqual(vecs.shape, (4, server.DIMS))
        np.testing.assert_allclose(np.linalg.norm(vecs, axis=1), 1, rtol=1e-5)
        for t, v in zip(texts, vecs):
            self.assertAlmostEqual(v[1] / v[0], ord(t[0]) / (len(t) + 2), places=3)
        self.assertEqual(m.shapes, [(1, 52), (1, 52), (2, 22)])

    def test_no_direction(self):
        m = Stand()
        for broken in (0, np.nan):
            m.broken = broken
            with self.assertRaises(RuntimeError):
                server.embed(m, ["a"])


class HTTPTest(unittest.TestCase):
    def setUp(self):
        self.model = Stand()
        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), server.make_handler(self.model))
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

    def test_embed(self):
        status, vecs = self.ask("POST", "/embed", json.dumps({"inputs": ["سلام", "b"], "normalize": True, "truncate": True}))
        self.assertEqual((status, len(vecs), len(vecs[0])), (200, 2, server.DIMS))
        self.assertAlmostEqual(vecs[1][1] / vecs[1][0], ord("b") / 3, places=2)
        self.assertEqual(self.ask("POST", "/embed", json.dumps({"inputs": "b"}))[1], [vecs[1]])

    def test_base64(self):
        status, vecs = self.ask("POST", "/embed", json.dumps({"inputs": ["سلام", "b"], "encoding_format": "base64"}))
        self.assertEqual((status, len(vecs)), (200, 2))
        v = np.frombuffer(base64.b64decode(vecs[1]), "<f4")
        self.assertEqual(len(v), server.DIMS)
        self.assertAlmostEqual(v[1] / v[0], ord("b") / 3, places=2)

    def test_health(self):
        self.assertEqual(self.ask("GET", "/health"), (200, {"status": "ok", "model": server.MODEL, "dims": server.DIMS}))

    def test_refused(self):
        for body in ("nonsense secret", "[]", "{}", '{"inputs": []}', '{"inputs": ["a", 3]}', '{"inputs": ["a", " "]}',
                     json.dumps({"inputs": ["a"] * (server.MAX_TEXTS + 1)})):
            status, answer = self.ask("POST", "/embed", body)
            self.assertEqual(status, 400, body[:40])
            self.assertNotIn("secret", answer["error"])
        self.assertEqual(self.ask("GET", "/other")[0], 404)
        self.assertEqual(self.ask("POST", "/other", "{}")[0], 404)

    def test_failed(self):
        self.model.broken = np.nan
        self.assertEqual(self.ask("POST", "/embed", '{"inputs": ["a"]}'), (500, {"error": "no vectors"}))


if __name__ == "__main__":
    unittest.main()
