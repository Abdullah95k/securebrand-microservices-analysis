"""Tests of the vector server with a stand-in model.

  python3 -m unittest test_server
"""

import base64
import contextlib
import hashlib
import http.client
import io
import json
import os
import subprocess
import sys
import tempfile
import threading
import types
import unittest
import unittest.mock
from http.server import ThreadingHTTPServer

import numpy as np

import fetch
import server


class Stand:
    """A model whose vector says how long the text was and what it began with."""

    dims = 1024

    def __init__(self):
        self.shapes = []
        self.broken = None

    def tokens(self, texts):
        return [[0] + [ord(c) for c in t][:server.MAX_TOKENS - 2] + [2] for t in texts]

    map = staticmethod(map)

    def first(self, ids, mask):
        self.shapes.append(ids.shape)
        if self.broken is not None:
            return np.full((len(ids), Stand.dims), self.broken, np.float32)
        out = np.zeros((len(ids), Stand.dims), np.float32)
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
        self.assertEqual(vecs.shape, (4, Stand.dims))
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


class PoolTest(unittest.TestCase):
    def test_pool(self):
        """Tokens that only fill a text up never count."""
        hidden = np.array([[[1, 0], [3, 0], [9, 9]], [[0, 2], [0, 4], [0, 6]]], np.float32)
        mask = np.array([[1, 1, 0], [1, 1, 1]])
        for how, want in {"cls": [[1, 0], [0, 2]], "last": [[3, 0], [0, 6]], "mean": [[2, 0], [0, 4]]}.items():
            np.testing.assert_allclose(server.pool(hidden, mask, how), want, err_msg=how)
        with self.assertRaises(ValueError):
            server.pool(hidden, mask, "other")

    def test_nothing(self):
        """A model that takes pictures too gets none; what the server doesn't
        know stops it at the start."""
        def want(name, kind, *shape):
            return types.SimpleNamespace(name=name, type=kind, shape=list(shape))
        ids = want("input_ids", "tensor(int64)", "n", "m")
        got = server.nothing([ids, want("image_features", "tensor(float)", "k", 512)])
        self.assertEqual({k: v.shape for k, v in got.items()}, {"image_features": (0, 512)})
        for other in (want("past", "tensor(float)", "k", 512), want("image_features", "tensor(float)", "k", "m"),
                      want("image_features", "tensor(int64)", "k", 512)):
            with self.assertRaises(SystemExit):
                server.nothing([ids, other])


class FetchTest(unittest.TestCase):
    def fetch(self, *files):
        with contextlib.redirect_stdout(io.StringIO()):
            fetch.main(self.dir.name, *files)

    def test_fetch(self):
        """A file is kept only if it is the one expected."""
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        body, path = b"weights", os.path.join(self.dir.name, "m.onnx")
        with unittest.mock.patch.object(fetch.urllib.request, "urlopen", lambda *a, **k: io.BytesIO(body)):
            self.fetch("m.onnx", "https://example.com/m", hashlib.sha256(body).hexdigest())
            with open(path, "rb") as f:
                self.assertEqual(f.read(), body)
            for bad in (("m.onnx", "https://example.com/m", "0" * 64), ("m.onnx", "http://example.com/m", "0" * 64),
                        ("../m.onnx", "https://example.com/m", "0" * 64), ("m.onnx",)):
                with self.assertRaises(SystemExit):
                    self.fetch(*bad)
            self.assertFalse(os.path.exists(path))

            # In 8 bits: the full model makes room for the small one.
            def tool(src, dst):
                with open(src, "rb") as f, open(dst, "wb") as g:
                    g.write(f.read()[:3])
            with unittest.mock.patch.dict(sys.modules, convert=types.SimpleNamespace(main=tool)), contextlib.redirect_stdout(io.StringIO()):
                fetch.main("--convert", self.dir.name, *(a for n in ("model.onnx", "model.onnx_data", "tokenizer.json")
                                                        for a in (n, "https://example.com/m", hashlib.sha256(body).hexdigest())))
        self.assertEqual(sorted(os.listdir(self.dir.name)), ["model-int8.onnx", "tokenizer.json"])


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
        self.assertEqual((status, len(vecs), len(vecs[0])), (200, 2, Stand.dims))
        self.assertAlmostEqual(vecs[1][1] / vecs[1][0], ord("b") / 3, places=2)
        self.assertEqual(self.ask("POST", "/embed", json.dumps({"inputs": "b"}))[1], [vecs[1]])

    def test_base64(self):
        status, vecs = self.ask("POST", "/embed", json.dumps({"inputs": ["سلام", "b"], "encoding_format": "base64"}))
        self.assertEqual((status, len(vecs)), (200, 2))
        v = np.frombuffer(base64.b64decode(vecs[1]), "<f4")
        self.assertEqual(len(v), Stand.dims)
        self.assertAlmostEqual(v[1] / v[0], ord("b") / 3, places=2)

    def test_prefixes(self):
        """A search and a text to be kept get the words of their own."""
        body = json.dumps({"inputs": ["b"]}), json.dumps({"inputs": ["b"], "prompt_name": "query"})
        with unittest.mock.patch.multiple(server, PREFIX="text: ", QUERY_PREFIX="q: "):
            stored, search = (self.ask("POST", "/embed", b)[1][0] for b in body)
            self.assertTrue(self.ask("GET", "/health")[1]["queries"])
        self.assertAlmostEqual(stored[1] / stored[0], ord("t") / 9, places=2)
        self.assertAlmostEqual(search[1] / search[0], ord("q") / 6, places=2)
        self.assertEqual(self.ask("POST", "/embed", '{"inputs": ["b"], "prompt_name": "other"}')[0], 400)

    def test_health(self):
        self.assertEqual(self.ask("GET", "/health"), (200, {"status": "ok", "model": "bge-m3-int8", "dims": Stand.dims, "queries": False}))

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
