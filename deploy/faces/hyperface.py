"""HyperFace's published checkpoint as an ONNX file (D-133), for the test
image: python hyperface.py HyperFace_50k_StyleGAN.ckpt hyperface-50k.onnx

HyperFace (Idiap, MIT) comes as a PyTorch checkpoint, a pickle, and a pickle
can run code. This reads its numbers only: any other name in it is refused,
and PyTorch isn't needed. The network is IR-50, as published: a convolution,
24 residual blocks and a linear layer to 512 values. The file takes the crop
blue first, as HyperFace was trained (models.json: "order": "bgr").
"""

import collections
import pickle
import sys
import zipfile

import numpy as np
import onnx
from onnx import TensorProto, helper, numpy_helper

SIDE = 112
# Channels in, channels out, first step; the first of each stage halves it.
STAGES = [(64, 64, 3), (64, 128, 4), (128, 256, 14), (256, 512, 3)]
BLOCKS = [(a if i == 0 else b, b, 2 if i == 0 else 1) for a, b, n in STAGES for i in range(n)]
STORAGES = {"FloatStorage": "<f4", "DoubleStorage": "<f8", "LongStorage": "<i8"}


class Reader(pickle.Unpickler):
    """A checkpoint's arrays, and nothing else."""

    def __init__(self, archive, root):
        super().__init__(archive.open(root + "/data.pkl"))
        self.archive, self.root = archive, root

    def find_class(self, module, name):
        if module == "torch" and name in STORAGES:
            return STORAGES[name]
        if (module, name) == ("torch._utils", "_rebuild_tensor_v2"):
            return self.tensor
        if module == "collections" and name in ("OrderedDict", "Counter"):
            return getattr(collections, name)
        raise pickle.UnpicklingError(f"the checkpoint names {module}.{name}")

    def persistent_load(self, pid):
        kind, dtype, key, _, count = pid
        if kind != "storage" or not key.isdigit():
            raise pickle.UnpicklingError("not a tensor's storage")
        return np.frombuffer(self.archive.read(f"{self.root}/data/{key}"), dtype, count)

    @staticmethod
    def tensor(storage, offset, size, stride, *_):
        count = int(np.prod(size, dtype=np.int64))
        dense = tuple(int(np.prod(size[i + 1 :], dtype=np.int64)) for i in range(len(size)))
        if any(n > 1 and s != d for n, s, d in zip(size, stride, dense)):
            raise pickle.UnpicklingError("a tensor that isn't stored in order")
        return storage[offset : offset + count].reshape(size)


def read(path):
    """The network's weights by name."""
    with zipfile.ZipFile(path) as z:
        root = next(n for n in z.namelist() if n.endswith("/data.pkl")).rsplit("/", 1)[0]
        state = Reader(z, root).load()["state_dict"]
    return {k[len("model.") :]: v for k, v in state.items() if k.startswith("model.")}


class Graph:
    def __init__(self, weights):
        self.weights, self.used = weights, set()
        self.nodes, self.consts = [], []

    def weight(self, name, shape):
        w = self.weights[name]
        if w.shape != tuple(shape):
            raise ValueError(f"{name}: {w.shape}, not {tuple(shape)}")
        self.used.add(name)
        return w

    def const(self, name, value):
        self.consts.append(numpy_helper.from_array(np.ascontiguousarray(value, np.float32), name))
        return name

    def node(self, op, inputs, name, **attrs):
        self.nodes.append(helper.make_node(op, inputs, [name], name, **attrs))
        return name

    def conv(self, x, at, a, b, size, stride):
        w = self.const(at + ".weight", self.weight(at + ".weight", (b, a, size, size)))
        pad = size // 2
        return self.node("Conv", [x, w], at, kernel_shape=[size, size], strides=[stride, stride], pads=[pad] * 4)

    def norm(self, x, at, n):
        names = [at + p for p in (".weight", ".bias", ".running_mean", ".running_var")]
        self.used.add(at + ".num_batches_tracked")
        return self.node("BatchNormalization", [x, *(self.const(p, self.weight(p, (n,))) for p in names)], at, epsilon=1e-5)

    def prelu(self, x, at, n):
        return self.node("PRelu", [x, self.const(at + ".weight", self.weight(at + ".weight", (n,)).reshape(n, 1, 1))], at)

    def block(self, x, at, a, b, stride):
        r = at + ".res_layer."
        y = self.norm(x, r + "0", a)
        y = self.conv(y, r + "1", a, b, 3, 1)
        y = self.prelu(self.norm(y, r + "2", b), r + "3", b)
        y = self.norm(self.conv(y, r + "4", b, b, 3, stride), r + "5", b)
        s = at + ".shortcut_layer"
        if a != b:
            x = self.norm(self.conv(x, s + ".0", a, b, 1, stride), s + ".1", b)
        elif stride > 1:
            x = self.node("MaxPool", [x], s, kernel_shape=[1, 1], strides=[stride, stride])
        return self.node("Add", [y, x], at)


def convert(weights, blocks=None, side=SIDE, size=512):
    blocks = blocks or BLOCKS
    g = Graph(weights)
    first, last = blocks[0][0], blocks[-1][1]
    x = g.conv("crop", "input_layer.0", 3, first, 3, 1)
    x = g.prelu(g.norm(x, "input_layer.1", first), "input_layer.2", first)
    for i, (a, b, stride) in enumerate(blocks):
        x = g.block(x, f"body.{i}", a, b, stride)
        side = (side + stride - 1) // stride
    x = g.node("Flatten", [g.norm(x, "output_layer.0", last)], "flat")
    # The last normalisation has no weights of its own: it goes into the
    # linear layer.
    o = "output_layer."
    std = np.sqrt(g.weight(o + "4.running_var", (size,)).astype(np.float64) + 1e-5)
    g.used.add(o + "4.num_batches_tracked")
    w = g.weight(o + "3.weight", (size, last * side * side)) / std[:, None]
    b = (g.weight(o + "3.bias", (size,)) - g.weight(o + "4.running_mean", (size,))) / std
    g.node("Gemm", [x, g.const(o + "3.weight", w), g.const(o + "3.bias", b)], "vector", transB=1)
    if left := set(weights) - g.used:
        raise ValueError(f"weights the network has no place for: {sorted(left)[:5]}")
    image = helper.make_tensor_value_info("crop", TensorProto.FLOAT, [1, 3, SIDE, SIDE])
    vector = helper.make_tensor_value_info("vector", TensorProto.FLOAT, [1, size])
    model = helper.make_model(
        helper.make_graph(g.nodes, "hyperface-50k-stylegan", [image], [vector], g.consts),
        opset_imports=[helper.make_opsetid("", 11)],
        ir_version=8,
        producer_name="sb-analysis",
    )
    onnx.checker.check_model(model)
    return model


if __name__ == "__main__":
    onnx.save(convert(read(sys.argv[1])), sys.argv[2])
