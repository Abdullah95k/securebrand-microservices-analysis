#!/bin/sh
# The picture reader beside today's model and others, as a Job: its server
# beside the command, in one container. When the command ends, so does the
# container. The arguments go to "sb-analysis models ask".
set -eu
OCR_HOST=127.0.0.1 OCR_THREADS="${CLASSIFY_THREADS:-4}" /opt/ocr/venv/bin/python /opt/ocr/server.py &
exec /usr/local/bin/sb-analysis models ask --writing http://127.0.0.1:8080 "$@"
