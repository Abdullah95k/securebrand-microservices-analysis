#!/bin/sh
# The comment classifier's test as a Job: its server beside the command, in
# one container, so the comments never leave it. The command waits until the
# server has learnt; when it ends, so does the container. The arguments go to
# "sb-analysis marks classify".
set -eu
CLASSIFY_HOST=127.0.0.1 /opt/classify/env/bin/python /opt/classify/server.py &
exec /usr/local/bin/sb-analysis marks classify --wait 6h "$@"
