#!/bin/sh
# The comment classifier's test as a Job: its server beside the command, in
# one container, so the small model's comments never leave it. The command waits until the
# server has learnt; when it ends, so does the container. The arguments go to
# "sb-analysis marks classify".
set -eu
CLASSIFY_HOST=127.0.0.1 /opt/classify/env/bin/python /opt/classify/server.py &
# One more reader, while the server learns: a plain classifier on vectors. It
# asks the provider of our vectors. If it fails, the small model still reads.
if [ "${CLASSIFY_VECTORS:-}" = 1 ]; then
  /usr/local/bin/sb-analysis marks vectors --wait 10m "$@" || echo "marks vectors: no readings, see above" >&2
fi
exec /usr/local/bin/sb-analysis marks classify --wait 6h --posts "$@"
