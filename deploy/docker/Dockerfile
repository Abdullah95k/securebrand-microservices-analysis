# syntax=docker/dockerfile:1.7
# sb-analysis's images:
#   default (or --target sb-analysis): sb-analysis and sb-eval, distroless
#   --target analysis-media: the same binaries with ffmpeg, for the media
#     workers (video key frames and audio for speech-to-text)
#   --target analysis-faces: the face server (REQ-028), Python with OpenCV's
#     YuNet and SFace on CPU (deploy/faces)
#   --target analysis-faces-compare: a test's image (D-133), sb-analysis with
#     the face models it compares; nothing live runs it
FROM golang:1.27-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath GOTOOLCHAIN=local
COPY go.mod go.sum ./
# If github.com/abdullah95k/securebrand-microservices (fbs's protos and
# migrations) is made private, pass a read-only token for it as the build
# secret go_modules_token (docker build --secret id=go_modules_token,env=VAR):
# the module is then fetched straight from GitHub. Without the secret,
# modules come from the public Go proxy as before. The token is used by this
# step only and never written to a layer.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=secret,id=go_modules_token \
    if [ -s /run/secrets/go_modules_token ]; then \
      apk add --no-cache git >/dev/null && \
      export GOPRIVATE=github.com/abdullah95k/securebrand-microservices \
        GIT_CONFIG_COUNT=1 \
        GIT_CONFIG_KEY_0="url.https://x-access-token:$(cat /run/secrets/go_modules_token)@github.com/abdullah95k/securebrand-microservices.insteadOf" \
        GIT_CONFIG_VALUE_0=https://github.com/abdullah95k/securebrand-microservices && \
      echo "go modules: securebrand-microservices fetched with the token"; \
    fi && go mod download
COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go build -ldflags="-s -w -X main.version=${VERSION}" -o /out/ ./cmd/sb-analysis ./cmd/sb-eval

FROM debian:12-slim AS analysis-media
RUN apt-get update \
 && apt-get install -y --no-install-recommends ffmpeg libheif-examples ca-certificates tini \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --uid 65532 --create-home --home-dir /home/nonroot nonroot
COPY --from=build /out/ /usr/local/bin/
ENV HOME=/tmp
USER 65532:65532
EXPOSE 9090
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/sb-analysis"]

# The face server. Both models come from OpenCV's model zoo on Hugging Face
# (YuNet: MIT; SFace: Apache 2.0), each pinned to a commit and its SHA-256,
# so the image needs no download at start. sb-analysis stays the default
# (last) stage.
FROM debian:12-slim AS analysis-faces
RUN apt-get update \
 && apt-get install -y --no-install-recommends python3 python3-venv tini \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --uid 65532 --create-home --home-dir /home/nonroot nonroot
COPY deploy/faces/requirements.txt /opt/faces/requirements.txt
RUN python3 -m venv /opt/faces/venv \
 && /opt/faces/venv/bin/pip install --no-cache-dir --disable-pip-version-check -r /opt/faces/requirements.txt
ADD --checksum=sha256:8f2383e4dd3cfbb4553ea8718107fc0423210dc964f9f4280604804ed2552fa4 \
    https://huggingface.co/opencv/face_detection_yunet/resolve/3cc26e7f1014a5ee5d74a42acee58bafc9d0a310/face_detection_yunet_2023mar.onnx \
    /models/face_detection_yunet_2023mar.onnx
ADD --checksum=sha256:0ba9fbfa01b5270c96627c4ef784da859931e02f04419c829e83484087c34e79 \
    https://huggingface.co/opencv/face_recognition_sface/resolve/3d7082438a6e4551e840c9b2bb60b71e8da4b524/face_recognition_sface_2021dec.onnx \
    /models/face_recognition_sface_2021dec.onnx
RUN chmod 0444 /models/*.onnx
COPY deploy/faces/server.py deploy/faces/test_server.py /opt/faces/
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 HOME=/tmp
WORKDIR /opt/faces
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/bin/tini", "--", "/opt/faces/venv/bin/python", "/opt/faces/server.py"]

# Face models side by side (D-133; deploy/faces/compare.py): a test's image,
# run once as a Job (the chart's faceCompare). Every model in models.json is
# a file here, pinned by its SHA-256 as above, its licence and source in
# models.json; none is in git.
FROM analysis-faces AS analysis-faces-compare
COPY --from=gcr.io/distroless/static-debian12:nonroot /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/sb-analysis /usr/local/bin/sb-analysis
COPY deploy/faces/compare.py deploy/faces/compare.sh deploy/faces/models.json deploy/faces/test_compare.py /opt/faces/
ENTRYPOINT ["/usr/bin/tini", "--", "/opt/faces/compare.sh"]

FROM gcr.io/distroless/static-debian12:nonroot AS sb-analysis
COPY --from=build /out/ /usr/local/bin/
USER nonroot:nonroot
EXPOSE 9090
ENTRYPOINT ["/usr/local/bin/sb-analysis"]
