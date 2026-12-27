"""Downloads a model's files for the vector server and checks each.

  python3 fetch.py [--convert] <folder> <file name> <https address> <sha256> [...]

A file whose SHA-256 is another one is deleted, and the run fails. With
--convert, model.onnx is then put in 8 bits (convert.py) as model-int8.onnx,
and the full one is deleted. It is run before the server, for a model that
isn't in the image (the chart's vectorsCheck.others).
"""

import hashlib
import os
import sys
import time
import urllib.request


def fetch(path, url, want):
    if not url.startswith("https://"):
        raise SystemExit(f"fetch: {os.path.basename(path)}: want an https address")
    for wait in (5, 20, 60, None):
        try:
            got = hashlib.sha256()
            with urllib.request.urlopen(url, timeout=60) as r, open(path, "wb") as f:
                while b := r.read(1 << 20):
                    got.update(b)
                    f.write(b)
            break
        except OSError as e:
            if wait is None:
                raise SystemExit(f"fetch: {os.path.basename(path)}: {type(e).__name__}") from None
            time.sleep(wait)
    if got.hexdigest() != want:
        os.remove(path)
        raise SystemExit(f"fetch: {os.path.basename(path)} is another file: {got.hexdigest()}")
    print(f"fetch: {os.path.basename(path)}, {os.path.getsize(path)} bytes, as expected", flush=True)


def convert(folder):
    """Puts the folder's model.onnx in 8 bits, in its place."""
    import convert as tool

    out = os.path.join(folder, "model-int8.onnx")
    start = time.monotonic()
    tool.main(os.path.join(folder, "model.onnx"), out)
    for name in os.listdir(folder):
        if name.startswith("model.onnx"):
            os.remove(os.path.join(folder, name))
    with open(out, "rb") as f:
        made = hashlib.file_digest(f, "sha256").hexdigest()
    print(f"fetch: model-int8.onnx, {os.path.getsize(out)} bytes, made in {time.monotonic() - start:.0f} s: {made}", flush=True)


def main(*args):
    in_8_bits, args = args[:1] == ("--convert",), [a for a in args if a != "--convert"]
    if len(args) < 4 or len(args) % 3 != 1:
        raise SystemExit(__doc__)
    folder, *files = args
    os.makedirs(folder, exist_ok=True)
    for i in range(0, len(files), 3):
        name, url, want = files[i:i + 3]
        if name != os.path.basename(name) or name in ("", ".", ".."):
            raise SystemExit(f"fetch: {name!r} isn't a file name")
        fetch(os.path.join(folder, name), url, want)
    if in_8_bits:
        convert(folder)


if __name__ == "__main__":
    main(*sys.argv[1:])
