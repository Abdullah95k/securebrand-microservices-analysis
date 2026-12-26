#!/bin/sh
# The comparison's Job: the models' server beside the command, in one
# container. The command waits for the server; when it ends, so does the
# container. The arguments go to "sb-analysis faces compare".
set -eu
/opt/faces/venv/bin/python /opt/faces/compare.py &
exec /usr/local/bin/sb-analysis faces compare "$@"
