#!/bin/sh
# The logo finder's test as a Job: its server beside the command, in one
# container. The command waits for the server; when it ends, so does the
# container. The arguments go to "sb-analysis logos run".
set -eu
LOGOS_HOST=127.0.0.1 /opt/logos/venv/bin/python /opt/logos/server.py &
exec /usr/local/bin/sb-analysis logos run "$@"
