"""Tests of the comment classifier's server with stand-ins: no model, no
public comments needed.

  python3 -m unittest -v test_server     (from deploy/classify)
"""

import csv
import http.client
import json
import os
import random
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
        for col, v in zip("ABCDEFGH", row):
            if isinstance(v, str):
                shared.append(f"<si><t>{v}</t></si>")
                cells.append(f'<c r="{col}{i}" t="s"><v>{len(shared) - 1}</v></c>')
            elif v is not None:
                cells.append(f'<c r="{col}{i}"><v>{v}</v></c>')
        lines.append(f'<row r="{i}">{"".join(cells)}</row>')
    with zipfile.ZipFile(path, "w") as z:
        z.writestr("xl/sharedStrings.xml", f"<sst {MAIN}>{''.join(shared)}</sst>")
        z.writestr("xl/worksheets/sheet1.xml", f"<worksheet {MAIN}><sheetData>{''.join(lines)}</sheetData></worksheet>")


def written(path, rows):
    """A table, its columns' names in the first line."""
    with open(path, "w", encoding="utf-8", newline="") as f:
        csv.writer(f).writerows(rows)


class Marks(unittest.TestCase):
    def read(self, head, **files):
        """The comments of a task whose files have these rows, or none."""
        with tempfile.TemporaryDirectory() as d:
            for src in server.TASKS[head].sources:
                stem, kind = os.path.splitext(src.file)
                if kind == ".csv":
                    written(os.path.join(d, src.file), files.get(stem.replace("-", "_"), [[src.text, src.mark]]))
                else:
                    workbook(os.path.join(d, src.file), files.get(stem, []))
            return server.marked(d, server.TASKS[head])

    def test_moods(self):
        got = self.read("sentiment", IRAQIDSAD=[["text", "label"], ["good  one", 0], ["bad one", 1.0], ["a fact", 2], ["both ways", 0], ["both ways", 1],
                                                ["good one", 0], ["no mark", None], ["odd mark", 7], ["abc", 1], ["x" * 500, 1]])
        self.assertEqual(got, [("good one", 0, 0), ("bad one", 1, 0), ("a fact", 2, 0)])

    news = [["Id", "Platform", "Comment", "Majority_Label", "", "", "", "Vulgar:V/HateSpeech:HS/None:-"],
            ["1", "Facebook", "well said", "Non-Offensive", "", "", "", "-"], ["2", "Twitter", "you fool", "Offensive", "", "", "", "-"],
            ["3", "Twitter", "a foul word", "Offensive", "", "", "", "V"], ["4", "Twitter", "all of them out", "Offensive", "", "", "", "HS"]]
    egypt = [["text", "label"], ["fine day", "Neutral"], ["an ass", "Offensive"], ["women can't", "Sexism"], ["well said", "Offensive"]]

    def test_insults(self):
        # The one that two files mark in two ways is in neither.
        got = self.read("toxicity", MPOLD=self.news, EGYPTIAN=self.egypt)
        self.assertEqual(got, [("you fool", 1, 0), ("a foul word", 1, 0), ("all of them out", 1, 0), ("fine day", 0, 1), ("an ass", 1, 1)])

    def test_hate(self):
        got = self.read("hate", MPOLD=self.news, EGYPTIAN=self.egypt)
        self.assertEqual(got, [("well said", 0, 0), ("you fool", 0, 0), ("a foul word", 0, 0), ("all of them out", 1, 0),
                               ("fine day", 0, 1), ("an ass", 0, 1), ("women can't", 1, 1)])

    def test_sarcasm(self):
        tweets = [["tweet", "sarcasm", "sentiment", "dialect"], ["great,\nagain no power", "TRUE", "negative", "msa"], ["it rains", "FALSE", "neutral", "gulf"]]
        got = self.read("sarcasm", ArSarcasm_v2_training=tweets, iSarcasmEval=[["id", "text", "sarcastic", "rephrase", "dialect"], ["1", "how clever", "1", "", "nile"]])
        self.assertEqual(got, [("great, again no power", 1, 0), ("it rains", 0, 0), ("how clever", 1, 2)])

    def test_labels_and_parts_left_out_fit(self):
        for head, task in server.TASKS.items():
            for src in task.sources:
                self.assertTrue(set(src.labels.values()) <= set(task.labels), (head, src.file))
                self.assertTrue(set(src.leave_out) <= set(src.labels.values()), (head, src.file))


class Splitting(unittest.TestCase):
    task = server.Task(["a", "b"], [server.Source("", "", "", {"0": "a", "1": "b"}, {"a": 3, "b": 2}), server.Source("", "", "", {"0": "a"}, {"a": 1}),
                                    server.Source("", "", "", {"1": "b"}, {})])

    def test_nothing_close_to_a_test_part_is_learnt(self):
        rng = np.random.default_rng(1)
        data = [("".join(rng.choice(list("abcdefghijklmnop"), 30)), i % 2, 0) for i in range(40)]
        data += [("".join(rng.choice(list("abcdefghijklmnop"), 30)), m, i) for m, i in [(0, 1), (0, 1), (1, 2), (1, 2)]]
        data += [(t + "!", m, i) for t, m, i in data]  # each again, nearly the same
        tests, rest = server.split(data, self.task)
        self.assertEqual([[sum(m == k for _, m in test) for k in (0, 1)] for test in tests], [[3, 2], [1, 0], [0, 0]])
        plain = {t.rstrip("!") for test in tests for t, _ in test}
        self.assertFalse(plain & {t.rstrip("!") for t, _ in rest})
        self.assertEqual(len(rest), 88 - 2 * len(plain))
        self.assertEqual(server.split(list(reversed(data)), self.task), (tests, rest))  # the same every time

    def test_what_one_answer_leaves_out_no_other_learns(self):
        text = ["the power is out", "what a lovely garden", "he is late once more"]
        tests = {"mood": [[(text[0], 1)], []], "insult": [[(text[1], 0)]]}
        rest = {"mood": [(text[1] + "!", 0), (text[2], 1)], "insult": [(text[0] + ".", 1), (text[2], 0)]}
        self.assertEqual(server.apart(tests, rest), {"mood": [(text[2], 1)], "insult": [(text[2], 0)]})

    def test_two_answers_from_one_file_leave_out_the_same(self):
        texts = ["".join(np.random.default_rng(i).choice(list("abcdefghijklmnop"), 30)) for i in range(400)]
        one, other = server.Task(["a", "b"], [server.Source("", "", "", {}, {"a": 40, "b": 40})]), server.Task(["a"], [server.Source("", "", "", {}, {"a": 80})])
        left = [{t for t, _ in server.split([(t, i % n, 0) for i, t in enumerate(texts)], task)[0][0]} for n, task in ((2, one), (1, other))]
        self.assertGreater(len(left[0] & left[1]), 65)

    def test_close(self):
        near = server.close_to(["the power is out again"], ["the power is out again!!", "what a lovely garden"], 0.5)
        self.assertEqual(near.tolist(), [True, False])


class Batches(unittest.TestCase):
    def test_every_comment_once_and_of_about_one_length(self):
        data = [("x" * (1 + i % 400), i) for i in range(1700)]
        parts = server.batches(data, random.Random(1))
        self.assertEqual(sorted(i for p in parts for _, i in p), list(range(1700)))
        self.assertEqual(len(parts), 54)
        self.assertEqual(sorted(len(p) for p in parts)[1:], [32] * 53)
        wide = sum(max(len(t) for t, _ in p) * len(p) for p in parts) / sum(len(t) for t, _ in data)
        self.assertLess(wide, 1.2)

    def test_answers_are_mixed_and_a_batch_asks_for_one(self):
        parts = {"mood": [("m" * (1 + i % 50), i) for i in range(640)], "insult": [("i" * (1 + i % 50), i) for i in range(320)]}
        plan = server.lessons(parts)
        self.assertEqual(len(plan), 2 * 30)
        for head, batch in plan:
            self.assertEqual({t[0] for t, _ in batch}, {head[0]})
        for round_ in (plan[:30], plan[30:]):  # every comment once in each round
            for head, data in parts.items():
                self.assertEqual(sorted(i for h, b in round_ if h == head for _, i in b), sorted(i for _, i in data))
        order = [h for h, _ in plan[:30]]
        self.assertGreater(sum(a != b for a, b in zip(order, order[1:])), 5)
        self.assertEqual(plan, server.lessons(parts))  # the same each time


class Scoring(unittest.TestCase):
    def test_the_average_of_the_labels(self):
        tests = [("t", 0)] * 8 + [("t", 1)] * 2
        got = [("none", 0.9)] * 7 + [("mild", 0.6)] * 2 + [("none", 0.6)]
        right, each = server.score(got, tests, ["none", "mild"])
        self.assertAlmostEqual(right, (87.5 + 50) / 2)
        self.assertEqual(each, "none: found 87.5, right 87.5, mild: found 50.0, right 50.0")


class Stand:
    """A model that says how long a text is, for both of its answers."""

    def read(self, texts, posts=None):
        both = [t + p for t, p in zip(texts, posts or [""] * len(texts))]
        return {h: [("positive" if len(t) < 5 else "negative", 0.75) for t in both] for h in ("sentiment", "toxicity")}


class Serving(unittest.TestCase):
    def setUp(self):
        self.state = {"ready": False, "sets": None, "model": Stand(), "lock": threading.Lock()}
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

    def test_a_post_is_read_with_its_comment(self):
        self.state["ready"] = True
        code, got = self.ask("POST", "/v1/classify", json.dumps({"texts": ["good", "good"], "posts": ["", "the post  above"]}))
        self.assertEqual((code, [x["sentiment"]["label"] for x in got["items"]]), (200, ["positive", "negative"]))

    def test_refuses(self):
        self.state["ready"] = True
        for body in ("", "{}", "[]", '{"texts": ["x"], "posts": []}', '{"texts": ["x"], "posts": [1]}', '{"texts": ["x"], "posts": "x"}', '{"texts": ["x"], "posts": ["a", "b"]}',
                     '{"texts": []}', '{"texts": "x"}', '{"texts": [1]}', json.dumps({"texts": ["x"] * (server.MAX_TEXTS + 1)})):
            self.assertEqual(self.ask("POST", "/v1/classify", body)[0], 400, body[:30])
        self.assertEqual(self.ask("POST", "/other", "{}")[0], 404)
        self.assertEqual(self.ask("GET", "/other")[0], 404)


if __name__ == "__main__":
    unittest.main()
