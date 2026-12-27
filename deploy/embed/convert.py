"""Makes BGE-M3's 8-bit file from the ONNX file BAAI publishes (MIT), or
another model's.

  python3 convert.py <model.onnx> <out.onnx>

The weights are put in 8 bits, one scale for each channel; the values between
the layers are put in 8 bits as they come, so no sample texts are needed.
reduce_range leaves the weights a bit of room: without it, processors that
have AVX2 or AVX-512 but not VNNI clip some sums (ONNX Runtime's guide,
"Quantize ONNX models"). The same versions give the same file: the image's
build compares its SHA-256. BGE-M3 takes about 6.5 GB of memory.

A model's own ready-made 8-bit file may be much slower: EmbeddingGemma 2's
keeps its weights in 8 bits but calculates in 32 (docs/design/text-vectors.md).
"""

import sys

import onnx
from onnxruntime.quantization import QuantType, onnx_quantizer, quantize_dynamic


def main(src, dst):
    # The tool writes the model out and reads it again after it has replaced
    # the Gemm layers, which takes 2 GB more. BGE-M3 has none.
    layers = {n.op_type for n in onnx.load(src, load_external_data=False).graph.node}
    if "Gemm" in layers:
        raise SystemExit("this model has Gemm layers: convert it the tool's own way")
    onnx_quantizer.save_and_reload_model_with_shape_infer = lambda model: model
    quantize_dynamic(src, dst, per_channel=True, reduce_range=True, weight_type=QuantType.QInt8)


if __name__ == "__main__":
    main(*sys.argv[1:])
