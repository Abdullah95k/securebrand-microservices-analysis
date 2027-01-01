"""Tests of the picture reader's server with stand-in models (no ONNX files
needed). With OCR_TEST_MODELS, the folder of the real ones, they read a
made-up picture too.

  python3 -m unittest -v test_server     (from deploy/ocr)
"""

import http.client
import json
import os
import tempfile
import threading
import unittest

import cv2
import numpy as np

import server

LETTERS = {"arabic": " ابتةدرسعقلمنهويمخصف0123456789%", "latin": " 0123456789%.,:abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"}


def seen(text, sure=0.9, at=0, step=10):
    """A line as a reader gives it: from left to right, as the eye sees it."""
    return [(c, sure, float(at + i * step)) for i, c in enumerate(text)]


def spoken(text):
    """Arabic as the eye sees it: its letters from left to right."""
    return text[::-1]


def text(line):
    return " ".join(server.logical("".join(c for c, _, _ in line)).split())


class Together(unittest.TestCase):
    """The two readers' answers for one line."""

    def test_a_number_the_arabic_reader_left_out(self):
        # "السعر 25,000 دينار": the eye sees the price in the middle.
        ours = seen(spoken("دينار")) + seen(spoken("السعر"), at=200)
        self.assertEqual(text(server.together(ours, seen("25,000", 0.7, 100))), "السعر 25,000 دينار")

    def test_a_word_in_latin_letters(self):
        ours = seen(spoken("تطبيق"), at=100)
        self.assertEqual(text(server.together(ours, seen("Zain", 0.8))), "تطبيق Zain")

    def test_what_it_misreads_in_arabic_letters_doesnt_count(self):
        ours = seen(spoken("السعر"))
        self.assertEqual(server.together(ours, seen("jaull", 0.99)), ours)
        self.assertEqual(server.together(ours, seen("1", 0.99, 20)), ours)

    def test_an_unsure_number_doesnt_count(self):
        ours = seen(spoken("السعر"), at=100)
        self.assertEqual(server.together(ours, seen("25", server.NUMBER - 0.01)), ours)

    def test_one_letter_alone_is_no_word(self):
        ours = seen(spoken("السعر"), at=100)
        self.assertEqual(server.together(ours, seen("a", 0.99)), ours)

    def test_a_number_both_saw_stands_once(self):
        ours = seen("077") + seen(spoken("اتصل"), at=100)
        self.assertEqual(text(server.together(ours, seen("0770", 0.9, 0, 9))), "اتصل 0770")

    def test_a_line_without_arabic_goes_to_the_surer_one(self):
        a, b = seen("2O27", 0.7), seen("2027", 0.9)
        self.assertEqual(server.together(a, b), b)
        self.assertEqual(server.together([], b), b)
        self.assertEqual(server.together([], []), [])


class Order(unittest.TestCase):
    def test_arabic_is_stored_as_it_is_spoken(self):
        self.assertEqual(server.logical(spoken("السعر") + " "), "السعر")
        self.assertEqual(server.logical("25,000 " + spoken("السعر")), "السعر 25,000")
        self.assertEqual(server.logical(spoken("(خصم)").translate(server.MIRRORED)), "(خصم)")
        self.assertEqual(server.logical("Free 50%"), "Free 50%")

    def test_lines_from_the_top_and_arabic_from_the_right(self):
        def line(t, x, y):
            return {"text": t, "box": np.array([[x, y], [x + 50, y], [x + 50, y + 20], [x, y + 20]], np.float32)}

        rows = [line("below", 0, 100), line("يسار", 0, 2), line("يمين", 100, 0)]
        self.assertEqual([a["text"] for a in server.in_order(rows)], ["يمين", "يسار", "below"])
        rows = [line("right", 100, 0), line("left", 0, 2)]
        self.assertEqual([a["text"] for a in server.in_order(rows)], ["left", "right"])


class Letters(unittest.TestCase):
    def test_the_readers_own_list(self):
        with tempfile.NamedTemporaryFile("w", suffix=".yml", encoding="utf-8") as f:
            f.write("PostProcess:\n  name: CTCLabelDecode\n  character_dict:\n  - '0'\n  - a\n  - ''''\n  - \"\\\"\"\n  - ا\n  - '-'\nOther: 1\n")
            f.flush()
            self.assertEqual(server.letters(f.name), ["0", "a", "'", '"', "ا", "-"])


class Net:
    """A network that gives back what it was told."""

    def __init__(self, name, answer):
        self.name, self.answer, self.shapes = name, answer, []

    def get_inputs(self):
        return [self]

    def run(self, _, feed):
        x = feed[self.name]
        self.shapes.append(x.shape)
        return [self.answer(x)]


def reader(kind, said):
    """A reader that sees one letter each 8 pixels, whatever the picture."""
    chars = [""] + list(LETTERS[kind])

    def answer(x):
        out = np.full((x.shape[0], x.shape[3] // 8, len(chars)), 0.001, np.float32)
        out[:, :, 0] = 0.9
        for i, c in enumerate(said):
            out[:, 2 * i + 1] = 0.001
            out[:, 2 * i + 1, chars.index(c)] = 0.8
        return out

    return Net("x", answer), chars


def models(ours, other):
    m = server.Models.__new__(server.Models)

    def marked(x):
        out = np.zeros((1, 1, *x.shape[2:]), np.float32)
        out[0, 0, 40:60, 50:250] = 0.95
        return out

    m.finder, m.readers = Net("x", marked), [reader("arabic", ours), reader("latin", other)]
    return m


class Serving(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.models = models(spoken("السعر").translate(str.maketrans("", "", " ")), "")
        cls.srv = server.ThreadingHTTPServer(("127.0.0.1", 0), server.make_handler(server.Pool(lambda: cls.models, 1)))
        threading.Thread(target=cls.srv.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.srv.shutdown()
        cls.srv.server_close()

    def ask(self, method, path, body=None):
        c = http.client.HTTPConnection("127.0.0.1", self.srv.server_address[1], timeout=20)
        try:
            c.request(method, path, body)
            r = c.getresponse()
            return r.status, json.loads(r.read())
        finally:
            c.close()

    def test_a_picture(self):
        img = cv2.imencode(".png", np.full((200, 320, 3), 255, np.uint8))[1].tobytes()
        status, got = self.ask("POST", "/v1/text", img)
        self.assertEqual(status, 200)
        self.assertEqual((got["reader"], got["text"], got["width"], got["height"]), (server.READER, "السعر", 320, 200))
        self.assertEqual(len(got["lines"]), 1)
        (x0, y0), _, (x1, y1), _ = got["lines"][0]["box"]
        # Wider than what was marked, and around it.
        self.assertTrue(30 < x0 < 50 and 250 < x1 < 270 and 20 < y0 < 40 and 60 < y1 < 80, got["lines"])

    def test_what_isnt_a_picture(self):
        self.assertEqual(self.ask("POST", "/v1/text", b"no picture")[0], 415)
        self.assertEqual(self.ask("POST", "/v1/text", b"")[0], 415)
        self.assertEqual(self.ask("POST", "/v1/else", b"x")[0], 404)
        self.assertEqual(self.ask("GET", "/healthz"), (200, {"status": "ok"}))

    def test_a_failure_says_nothing_about_the_picture(self):
        broken = server.Models.__new__(server.Models)
        with self.assertRaises(AttributeError):
            server.analyse(np.zeros((9, 9, 3), np.uint8), broken)
        was, self.models.finder = self.models.finder, None
        try:
            img = cv2.imencode(".png", np.zeros((40, 40, 3), np.uint8))[1].tobytes()
            self.assertEqual(self.ask("POST", "/v1/text", img), (500, {"error": "reading failed"}))
        finally:
            self.models.finder = was


@unittest.skipUnless(os.environ.get("OCR_TEST_MODELS"), "OCR_TEST_MODELS isn't set")
class Real(unittest.TestCase):
    def test_a_printed_line(self):
        where = os.environ["OCR_TEST_MODELS"]
        m = server.Models(os.path.join(where, "finder.onnx"), [os.path.join(where, d) for d in ("arabic", "latin")], 2)
        img = np.full((240, 640, 3), 255, np.uint8)
        cv2.putText(img, "BAGHDAD 2027", (40, 140), cv2.FONT_HERSHEY_SIMPLEX, 2, (30, 30, 30), 5, cv2.LINE_AA)
        got = server.analyse(img, m)
        self.assertEqual(got["text"].upper(), "BAGHDAD 2027", got)
        self.assertEqual(server.analyse(np.full((240, 640, 3), 255, np.uint8), m)["text"], "")


if __name__ == "__main__":
    unittest.main()
