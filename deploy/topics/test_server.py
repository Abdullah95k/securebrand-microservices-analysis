"""Tests of the topic classifiers' server with stand-ins: no model needed.
With TOPICS_TEST_MODELS, the folder of the real ones, each of them answers too.

  python3 -m unittest -v test_server     (from deploy/topics)
"""

import http.client
import json
import os
import tempfile
import threading
import unittest
from http.server import ThreadingHTTPServer

import server

CONFIGS = {
    "all": {"model_type": "GLiClass"},
    "one": {"model_type": "modernbert", "id2label": {"0": "not_entailment", "1": "entailment"}},
    "web": {"model_type": "modernbert", "id2label": {"10": "topic_c", "9": "topic_b", "0": "topic_a"}},
}


class StandIn:
    """Scores a label by whether the text has it."""

    loaded = []

    def __init__(self, folder, about, threads):
        self.about = about
        StandIn.loaded.append(os.path.basename(folder))

    def fit(self, texts, labels, at_once):
        if "fail" in texts:
            raise RuntimeError("about: " + texts[0])
        if self.about["kind"] == "fixed":
            return [[0.5] * len(self.about["answers"]) for _ in texts]
        return [[float(label in t) for label in ls] for t, ls in zip(texts, labels)]


class Places(unittest.TestCase):
    def test_parts(self):
        labels = [str(i) for i in range(41)]
        self.assertEqual(server.parts(labels, 0), [list(range(41))])
        self.assertEqual(server.parts(labels[:40], 40), [list(range(40))])
        halves = server.parts(labels[:40], 20)
        self.assertEqual([len(p) for p in halves], [20, 20])
        self.assertEqual(halves[0][:3], [0, 2, 4])
        for most in (1, 20, 25):
            got = server.parts(labels, most)
            self.assertLessEqual(max(map(len, got)), most)
            self.assertEqual(sorted(i for p in got for i in p), list(range(41)))


class Answers(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        for name, config in CONFIGS.items():
            os.mkdir(os.path.join(self.dir.name, name))
            with open(os.path.join(self.dir.name, name, "config.json"), "w", encoding="utf-8") as f:
                json.dump(config, f)
        os.mkdir(os.path.join(self.dir.name, "not a model"))
        StandIn.loaded = []
        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), server.make_handler(server.Models(self.dir.name, 1, StandIn)))
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.addCleanup(self.srv.server_close)
        self.addCleanup(self.srv.shutdown)

    def ask(self, method, path, body=None):
        c = http.client.HTTPConnection("127.0.0.1", self.srv.server_port, timeout=10)
        self.addCleanup(c.close)
        c.request(method, path, None if body is None else body if isinstance(body, bytes) else json.dumps(body).encode())
        r = c.getresponse()
        return r.status, json.loads(r.read())

    def test_says_what_each_is(self):
        status, got = self.ask("GET", "/healthz")
        self.assertEqual(status, 200)
        self.assertEqual(got["models"], {
            "all": {"kind": "together", "answers": []},
            "one": {"kind": "pairs", "answers": []},
            "web": {"kind": "fixed", "answers": ["topic_a", "topic_b", "topic_c"]},
        })

    def test_one_in_memory_at_a_time(self):
        for model in ("all", "all", "one"):
            got = self.ask("POST", "/v1/fit", {"model": model, "texts": ["ab", "c"], "labels": [["a", "c"], ["c"]], "at_once": 1})
            self.assertEqual(got, (200, {"scores": [[1, 0], [1]]}))
        self.assertEqual(self.ask("POST", "/v1/fit", {"model": "web", "texts": ["ab"]}), (200, {"scores": [[0.5] * 3]}))
        self.assertEqual(StandIn.loaded, ["all", "one", "web"])

    def test_refuses(self):
        good = {"model": "one", "texts": ["a"], "labels": [["b"]]}
        for what, change in {
            "another model": {"model": "../one"},
            "a list as its name": {"model": ["one"]},
            "no text": {"texts": []},
            "an empty text": {"texts": [""]},
            "too many texts": {"texts": ["a"] * 65, "labels": [["b"]] * 65},
            "no labels": {"labels": None},
            "a text without labels": {"texts": ["a", "b"]},
            "an empty list": {"labels": [[]]},
            "labels for one that has its own": {"model": "web"},
            "half a label": {"at_once": 0.5},
        }.items():
            self.assertEqual(self.ask("POST", "/v1/fit", good | change)[0], 400, what)
        for body in (b"", b"[]", b"1", b"{", b'{"texts": ["a"]}'):
            self.assertEqual(self.ask("POST", "/v1/fit", body)[0], 400, body)
        self.assertEqual(self.ask("POST", "/v1/other", good)[0], 404)
        self.assertEqual(self.ask("GET", "/v1/fit")[0], 404)
        self.assertEqual(StandIn.loaded, [])

    def test_a_failure_repeats_no_text(self):
        status, got = self.ask("POST", "/v1/fit", {"model": "one", "texts": ["fail"], "labels": [["b"]]})
        self.assertEqual((status, got), (500, {"error": "RuntimeError"}))


@unittest.skipUnless(os.environ.get("TOPICS_TEST_MODELS"), "TOPICS_TEST_MODELS isn't set")
class Real(unittest.TestCase):
    """The models themselves, on made-up texts."""

    TEXTS = ["الكهرباء مقطوعة عن حي الجامعة منذ يومين ولا أحد يرد", "فوز المنتخب الوطني على ضيفه بهدفين في المباراة"]
    LABELS = {"ar": ["الكهرباء", "كرة القدم", "التعليم"], "en": ["This text is about electricity.", "This text is about football.", "This text is about education."]}

    def test_each_answers(self):
        models = server.Models(os.environ["TOPICS_TEST_MODELS"], 4)
        self.assertEqual({a["kind"] for a in models.about.values()}, {"together", "pairs", "fixed"})
        for name, about in models.about.items():
            with self.subTest(name):
                if about["kind"] == "fixed":
                    got = models.fit(name, self.TEXTS, None, 0)
                    topics = [i for i, a in enumerate(about["answers"]) if a.startswith("topic_")]
                    self.assertEqual(len(topics), 24)
                    self.assertEqual(about["answers"][max(topics, key=got[1].__getitem__)], "topic_sports_fitness")
                    continue
                labels = self.LABELS["ar" if about["kind"] == "together" else "en"]
                for at_once in (0, 2):
                    got = models.fit(name, self.TEXTS, [labels, labels], at_once)
                    self.assertEqual([max(range(3), key=row.__getitem__) for row in got], [0, 1], got)
                    self.assertTrue(all(0 <= s <= 1 for row in got for s in row), got)
                # More labels for one text than for the other, in another order.
                other = models.fit(name, self.TEXTS, [labels[::-1], labels[1:2]], 0)
                self.assertEqual([len(row) for row in other], [3, 1])
                self.assertEqual(max(range(3), key=other[0].__getitem__), 2)


if __name__ == "__main__":
    unittest.main()
