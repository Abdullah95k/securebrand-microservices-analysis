"""Turns a public set that is kept as parquet files into a plain table, once,
while the image is built: the server reads plain tables itself.

  python sets.py OUT.csv IN.parquet...
"""

import csv
import sys

import duckdb

db = duckdb.connect(config={"threads": 1})
with open(sys.argv[1], "w", encoding="utf-8", newline="") as f:
    out = csv.writer(f)
    out.writerow(["text", "label"])
    for path in sys.argv[2:]:
        out.writerows(db.execute("SELECT text, label FROM read_parquet(?)", [path]).fetchall())
