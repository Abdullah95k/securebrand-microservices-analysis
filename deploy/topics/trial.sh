#!/bin/sh
# The test of ready-made topic classifiers as a Job: their server beside the
# command, in one container, so no text leaves it for them. The command waits
# for the server; when it ends, so does the container. The arguments go to
# "sb-analysis specialists --ready". CLASSIFY_THREADS is the Job's own name for
# it (the chart's classifyTrial runs this image, too).
set -eu
TOPICS_HOST=127.0.0.1 TOPICS_THREADS="${CLASSIFY_THREADS:-4}" /opt/classify/env/bin/python /opt/topics/server.py &
exec /usr/local/bin/sb-analysis specialists --ready http://127.0.0.1:8080 "$@"
