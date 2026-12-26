"""What hyperface.py takes from a checkpoint, and what it refuses. The real
file's conversion is held to its SHA-256 in the Dockerfile."""

import collections
import io
import os
import pickle
import tempfile
import unittest
import zipfile

import numpy as np

import hyperface


class Global:
    """Pickled as the bare name of something."""

    def __init__(self, module, name):
        self.at = (module, name)


class Tensor:
    def __init__(self, key, array, stride=None):
        self.key, self.array = key, array
        self.stride = stride or tuple(s // array.itemsize for s in array.strides)


class Writer(pickle._Pickler):
    """Writes a checkpoint the way PyTorch does, without it."""

    def save(self, obj, save_persistent_id=True):
        if isinstance(obj, Global):
            return self.write(pickle.GLOBAL + "{}\n{}\n".format(*obj.at).encode())
        if isinstance(obj, Tensor):
            self.save(Global("torch._utils", "_rebuild_tensor_v2"))
            self.write(pickle.MARK)
            self.write(pickle.MARK)
            for x in ("storage", Global("torch", "FloatStorage"), obj.key, "cpu", obj.array.size):
                self.save(x)
            self.write(pickle.TUPLE + pickle.BINPERSID)
            for x in (0, obj.array.shape, obj.stride, False, collections.OrderedDict()):
                self.save(x)
            return self.write(pickle.TUPLE + pickle.REDUCE)
        return super().save(obj, save_persistent_id)


def checkpoint(path, state, arrays):
    out = io.BytesIO()
    Writer(out, 2).dump({"state_dict": state})
    with zipfile.ZipFile(path, "w") as z:
        z.writestr("archive/data.pkl", out.getvalue())
        for key, a in arrays.items():
            z.writestr(f"archive/data/{key}", a.tobytes())


class ReadTest(unittest.TestCase):
    def read(self, state, arrays=None):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "c.ckpt")
            checkpoint(path, state, arrays or {})
            return hyperface.read(path)

    def test_numbers(self):
        a = np.arange(6, dtype=np.float32).reshape(2, 3)
        got = self.read({"model.x": Tensor("0", a), "head.y": Tensor("0", a)}, {"0": a})
        self.assertEqual(list(got), ["x"])
        np.testing.assert_array_equal(got["x"], a)

    def test_refuses_anything_else(self):
        for name in (("os", "system"), ("builtins", "eval"), ("torch", "load"), ("collections", "namedtuple")):
            with self.assertRaises(pickle.UnpicklingError):
                self.read({"model.x": Global(*name)})

    def test_refuses_another_order(self):
        a = np.arange(6, dtype=np.float32).reshape(2, 3)
        with self.assertRaises(pickle.UnpicklingError):
            self.read({"model.x": Tensor("0", a, (1, 2))}, {"0": a})


def weights(blocks, side, size):
    """Made-up weights for a small network of the same build."""
    r = np.random.default_rng(1)
    out = {}

    def norm(at, n):
        for part in ("weight", "bias", "running_mean", "running_var"):
            out[f"{at}.{part}"] = r.random(n, np.float32) + 0.5
        out[at + ".num_batches_tracked"] = np.int64(1)

    def conv(at, a, b, k):
        out[at + ".weight"] = r.standard_normal((b, a, k, k), np.float32)

    first, last = blocks[0][0], blocks[-1][1]
    conv("input_layer.0", 3, first, 3)
    norm("input_layer.1", first)
    out["input_layer.2.weight"] = r.random(first, np.float32)
    for i, (a, b, _) in enumerate(blocks):
        at = f"body.{i}.res_layer."
        norm(at + "0", a)
        conv(at + "1", a, b, 3)
        norm(at + "2", b)
        out[at + "3.weight"] = r.random(b, np.float32)
        conv(at + "4", b, b, 3)
        norm(at + "5", b)
        if a != b:
            conv(f"body.{i}.shortcut_layer.0", a, b, 1)
            norm(f"body.{i}.shortcut_layer.1", b)
    norm("output_layer.0", last)
    out["output_layer.3.weight"] = r.standard_normal((size, last * side * side), np.float32)
    out["output_layer.3.bias"] = r.random(size, np.float32)
    out["output_layer.4.running_mean"] = r.random(size, np.float32)
    out["output_layer.4.running_var"] = r.random(size, np.float32) + 0.5
    out["output_layer.4.num_batches_tracked"] = np.int64(1)
    return out


class ConvertTest(unittest.TestCase):
    BLOCKS = [(4, 4, 2), (4, 8, 2)]

    def test_every_weight_has_its_place(self):
        w = weights(self.BLOCKS, 28, 5)
        hyperface.convert(w, self.BLOCKS, size=5)
        with self.assertRaises(ValueError):
            hyperface.convert(w | {"body.9.x": np.zeros(1)}, self.BLOCKS, size=5)
        with self.assertRaises(ValueError):
            hyperface.convert(w | {"output_layer.3.bias": np.zeros(4, np.float32)}, self.BLOCKS, size=5)
        del w["body.1.res_layer.4.weight"]
        with self.assertRaises(KeyError):
            hyperface.convert(w, self.BLOCKS, size=5)


if __name__ == "__main__":
    unittest.main()
