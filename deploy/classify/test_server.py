"""Tests of the comment classifier's server with stand-ins: no model, no
public comments needed.

  python3 -m unittest -v test_server     (from deploy/classify)
"""

import http.client
import json
import os
import tempfile
import threading
import unittest
import zipfile

import numpy as np

import server

MAIN = 'xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"'


def workbook(path, rows):
    """A workbook as the public ones are: texts in the shared list, numbers
    in the cells."""
    shared, lines = [], []
    for i, row in enumerate(rows, 1):
        cells = []
        for col, v in zip("ABCD", row):
            if isinstance(v, str):
                shared.append(f"<si><t>{v}</t></si>")
                cells.append(f'<c r="{col}{i}" t="s"><v>{len(shared) - 1}</v></c>')
            elif v is not None:
                cells.append(f'<c r="{col}{i}"><v>{v}</v></c>')
        lines.append(f'<row r="{i}">{"".join(cells)}</row>')
    with zipfile.ZipFile(path, "w") as z:
        z.writestr("xl/sharedStrings.xml", f"<sst {MAIN}>{''.join(shared)}</sst>")
        z.writestr("xl/worksheets/sheet1.xml", f"<worksheet {MAIN}><sheetData>{''.join(lines)}</sheetData></worksheet>")


class Marks(unittest.TestCase):
    def read(self, head, rows):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "x.xlsx")
            workbook(path, rows)
            return server.marked(path, server.TASKS[head])

    def test_moods(self):
        got = self.read("sentiment", [["text", "label"], ["good  one", 0], ["bad one", 1.0], ["a fact", 2], ["both ways", 0], ["both ways", 1],
                                      ["good one", 0], ["no mark", None], ["odd mark", 7], ["abc", 1], ["x" * 500, 1]])
        self.assertEqual(got, [("good one", 0), ("bad one", 1), ("a fact", 2)])

    def test_insults(self):
        got = self.read("toxicity", [["Id", "Platform", "Comment", "Majority_Label"], ["1", "Facebook", "well said", "Non-Offensive"],
                                     ["2", "Twitter", "you fool", "Offensive"]])
        self.assertEqual(got, [("well said", 0), ("you fool", 1)])


class Splitting(unittest.TestCase):
    task = server.Task("", "", "", {"0": "a", "1": "b"}, {"a": 3, "b": 2}, 0)

    def test_nothing_close_to_the_test_part_is_learnt(self):
        rng = np.random.default_rng(1)
        data = [("".join(rng.choice(list("abcdefghijklmnop"), 30)), i % 2) for i in range(40)]
        data += [(t + "!", m) for t, m in data]  # each again, nearly the same
        tests, rest = server.split(data, self.task)
        self.assertEqual([sum(m == k for _, m in tests) for k in (0, 1)], [3, 2])
        plain = {t.rstrip("!") for t, _ in tests}
        self.assertFalse(plain & {t.rstrip("!") for t, _ in rest})
        self.assertEqual(len(rest), 80 - 2 * len(plain))
        self.assertEqual(server.split(list(reversed(data)), self.task), (tests, rest))  # the same every time

    def test_close(self):
        near = server.close_to(["the power is out again"], ["the power is out again!!", "what a lovely garden"], 0.5)
        self.assertEqual(near.tolist(), [True, False])


class Batches(unittest.TestCase):
    def test_every_comment_once_and_of_about_one_length(self):
        data = [("x" * (1 + i % 400), i) for i in range(1700)]
        parts = server.batches(data)
        self.assertEqual(sorted(i for p in parts for _, i in p), list(range(1700)))
        self.assertEqual(len(parts), 54)
        self.assertEqual(sorted(len(p) for p in parts)[1:], [32] * 53)
        wide = sum(max(len(t) for t, _ in p) * len(p) for p in parts) / sum(len(t) for t, _ in data)
        self.assertLess(wide, 1.15)
        self.assertEqual(parts, server.batches(data))  # the same each time
        first = [len(p[0][0]) for p in parts[:10]]
        self.assertNotEqual(first, sorted(first))  # not from short to long


class Scoring(unittest.TestCase):
    def test_the_average_of_the_labels(self):
        tests = [("t", 0)] * 8 + [("t", 1)] * 2
        got = [("none", 0.9)] * 7 + [("mild", 0.6)] * 2 + [("none", 0.6)]
        right, each = server.score(got, tests, ["none", "mild"])
        self.assertAlmostEqual(right, (87.5 + 50) / 2)
        self.assertEqual(each, "none: found 87.5, right 87.5, mild: found 50.0, right 50.0")


class Stand:
    """A model that says how long a text is."""

    def read(self, texts):
        return [("positive" if len(t) < 5 else "negative", 0.75) for t in texts]


class Serving(unittest.TestCase):
    def setUp(self):
        self.state = {"ready": False, "sets": None, "models": {"sentiment": Stand(), "toxicity": Stand()}, "lock": threading.Lock()}
        self.srv = server.ThreadingHTTPServer(("127.0.0.1", 0), server.make_handler(self.state))
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()

    def tearDown(self):
        self.srv.shutdown()
        self.srv.server_close()

    def ask(self, method, path, body=None):
        c = http.client.HTTPConnection("127.0.0.1", self.srv.server_port, timeout=10)
        c.request(method, path, body)
        r = c.getresponse()
        answer = r.status, json.loads(r.read())
        c.close()
        return answer

    def test_closed_until_it_has_learnt(self):
        self.assertEqual(self.ask("GET", "/healthz"), (503, {"ready": False}))
        self.assertEqual(self.ask("POST", "/v1/classify", '{"texts":["x"]}')[0], 503)
        self.state["ready"] = True
        self.assertEqual(self.ask("GET", "/healthz"), (200, {"ready": True}))

    def test_gives_what_it_learns_from_before_it_has_learnt(self):
        self.assertEqual(self.ask("GET", "/v1/sets")[0], 503)
        self.state["sets"] = {"sentiment": {"labels": ["positive"], "test": [("a", 0)], "learn": [("b", 0)]}}
        self.assertEqual(self.ask("GET", "/v1/sets"), (200, {"sentiment": {"labels": ["positive"], "test": [["a", 0]], "learn": [["b", 0]]}}))

    def test_answers(self):
        self.state["ready"] = True
        code, got = self.ask("POST", "/v1/classify", json.dumps({"texts": ["good", "a  long one"]}))
        self.assertEqual((code, got), (200, {"items": [
            {"sentiment": {"label": "positive", "score": 0.75}, "toxicity": {"label": "positive", "score": 0.75}},
            {"sentiment": {"label": "negative", "score": 0.75}, "toxicity": {"label": "negative", "score": 0.75}}]}))

    def test_refuses(self):
        self.state["ready"] = True
        for body in ("", "{}", '{"texts": []}', '{"texts": "x"}', '{"texts": [1]}', json.dumps({"texts": ["x"] * (server.MAX_TEXTS + 1)})):
            self.assertEqual(self.ask("POST", "/v1/classify", body)[0], 400, body[:30])
        self.assertEqual(self.ask("POST", "/other", "{}")[0], 404)
        self.assertEqual(self.ask("GET", "/other")[0], 404)


if __name__ == "__main__":
    unittest.main()
