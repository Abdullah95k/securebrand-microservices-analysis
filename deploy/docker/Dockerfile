# syntax=docker/dockerfile:1.7
# sb-analysis's images:
#   default (or --target sb-analysis): sb-analysis and sb-eval, distroless
#   --target analysis-media: the same binaries with ffmpeg, for the media
#     workers (video key frames and audio for speech-to-text)
#   --target analysis-faces: the face server (REQ-028), Python with OpenCV's
#     YuNet and SFace on CPU (deploy/faces)
#   --target analysis-faces-compare: a test's image (D-133), sb-analysis with
#     the face models it compares; nothing live runs it
#   --target analysis-embed: the vector server (D-154), Python with BGE-M3 in
#     8 bits on CPU (deploy/embed)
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

# HyperFace (Idiap; MIT) is published as a PyTorch checkpoint: its numbers go
# into an ONNX file here (deploy/faces/hyperface.py), without PyTorch and
# without running anything from it. The file must be the very one that was
# compared with the published network in PyTorch (26 Dec 2026: every value
# the same to 0.000001).
FROM analysis-faces AS hyperface
USER 0:0
RUN /opt/faces/venv/bin/pip install --no-cache-dir --disable-pip-version-check onnx==1.24.0 protobuf==7.37.1 ml_dtypes==0.7.0
ADD --checksum=sha256:75e192a8036091a57d2f5162513fd4e31518ffec6aded92691cd7b8ddf8c563e \
    https://huggingface.co/Idiap/HyperFace-50k-StyleGAN/resolve/f9443b0d250541369522ade6d1cd6b98aea20a3d/HyperFace_50k_StyleGAN.ckpt \
    /build/hyperface.ckpt
COPY deploy/faces/hyperface.py deploy/faces/test_hyperface.py /build/
WORKDIR /build
RUN /opt/faces/venv/bin/python -m unittest test_hyperface \
 && /opt/faces/venv/bin/python hyperface.py hyperface.ckpt hyperface.onnx \
 && echo "779773b42b8ffebd5640ef1ae7c1d7f2423500a2c1484fd7dde629768e2efa0e  hyperface.onnx" | sha256sum -c -

# Face models side by side (D-133; deploy/faces/compare.py): a test's image,
# run once as a Job (the chart's faceCompare). Every model in models.json is
# a file here, pinned by its SHA-256 as above, its licence and source in
# models.json; none is in git.
FROM analysis-faces AS analysis-faces-compare
COPY --from=gcr.io/distroless/static-debian12:nonroot /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
# AuraFace (fal; Apache 2.0): of its repository the recognition model only.
ADD --checksum=sha256:a7933ea5330113b01c9b60351d8f4c33003f145d8470ac5f0e52ee2effe25c60 --chmod=0444 \
    https://huggingface.co/fal/AuraFace-v1/resolve/af6d057c9b0ec4071d4c49c80e3539258798b609/glintr100.onnx \
    /models/auraface-v1-glintr100.onnx
COPY --from=hyperface --chmod=0444 /build/hyperface.onnx /models/hyperface-50k-stylegan.onnx
COPY --from=build /out/sb-analysis /usr/local/bin/sb-analysis
COPY deploy/faces/compare.py deploy/faces/compare.sh deploy/faces/models.json deploy/faces/test_compare.py /opt/faces/
ENTRYPOINT ["/usr/bin/tini", "--", "/opt/faces/compare.sh"]

# The vector server (D-154). BGE-M3 is BAAI's, MIT licence: its published ONNX
# file, pinned to a commit and its SHA-256, is put in 8 bits here
# (deploy/embed/convert.py). The result must be the very file that was measured
# on the public Iraqi sets (27 Dec 2026; docs/design/text-vectors.md).
FROM debian:13-slim AS embed-base
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates python3 python3-venv tini \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --uid 65532 --create-home --home-dir /home/nonroot nonroot
COPY deploy/embed/requirements.txt /opt/embed/requirements.txt
RUN python3 -m venv /opt/embed/venv \
 && /opt/embed/venv/bin/pip install --no-cache-dir --disable-pip-version-check --no-deps -r /opt/embed/requirements.txt
# What convert.py needs: below, and for another model in a check's Job.
RUN /opt/embed/venv/bin/pip install --no-cache-dir --disable-pip-version-check --no-deps \
    onnx==1.24.0 protobuf==7.37.1 ml_dtypes==0.7.0 typing_extensions==4.16.0 flatbuffers==26.12.11 packaging==26.4
# onnxruntime sends usage events to Microsoft unless told not to (its
# Privacy.md; server.py sets it too).
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 HOME=/tmp ORT_DISABLE_TELEMETRY=1

FROM embed-base AS bge-m3
ADD --checksum=sha256:f84251230831afb359ab26d9fd37d5936d4d9bb5d1d5410e66442f630f24435b \
    https://huggingface.co/BAAI/bge-m3/resolve/5617a9f61b028005a4858fdac845db406aefb181/onnx/model.onnx \
    /build/model.onnx
ADD --checksum=sha256:1eebfb28493f67bba03ce0ef64bfdc7fc5a3bd9d7493f818bb1d78cd798416b4 \
    https://huggingface.co/BAAI/bge-m3/resolve/5617a9f61b028005a4858fdac845db406aefb181/onnx/model.onnx_data \
    /build/model.onnx_data
COPY deploy/embed/convert.py /build/
WORKDIR /build
RUN /opt/embed/venv/bin/python convert.py model.onnx bge-m3-int8.onnx \
 && echo "e05d27e444606cd8b04e81c89afb911af54ea3cca0813dd0530422a396a09611  bge-m3-int8.onnx" | sha256sum -c -

FROM embed-base AS analysis-embed
# Made first: --chmod below would give the folder it makes the file's mode, and
# then the server's user can't enter it.
RUN mkdir /models
ADD --checksum=sha256:6710678b12670bc442b99edc952c4d996ae309a7020c1fa0096dd245c2faf790 --chmod=0444 \
    https://huggingface.co/BAAI/bge-m3/resolve/5617a9f61b028005a4858fdac845db406aefb181/onnx/tokenizer.json \
    /models/tokenizer.json
COPY --from=bge-m3 --chmod=0444 /build/bge-m3-int8.onnx /models/bge-m3-int8.onnx
COPY deploy/embed/server.py deploy/embed/fetch.py deploy/embed/convert.py deploy/embed/test_server.py /opt/embed/
WORKDIR /opt/embed
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/bin/tini", "--", "/opt/embed/venv/bin/python", "/opt/embed/server.py"]

# The logo finder (docs/design/logos.md): OWLv2 (Google; Apache 2.0) finds the
# places, SigLIP 2 (Google; Apache 2.0) makes their fingerprints. Both are ONNX
# files made from Google's own by others, pinned to a commit and their SHA-256;
# they hold numbers only, no code. prompts.npy and table.npz are our own.
FROM debian:13-slim AS analysis-logos
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates python3 python3-venv tini \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --uid 65532 --create-home --home-dir /home/nonroot nonroot
COPY deploy/logos/requirements.txt /opt/logos/requirements.txt
RUN python3 -m venv /opt/logos/venv \
 && /opt/logos/venv/bin/pip install --no-cache-dir --disable-pip-version-check --no-deps -r /opt/logos/requirements.txt \
 && mkdir /models
ADD --checksum=sha256:6f1380a3d9b408c57608de82805d190d984d34494a87d001b71b3d01e456c537 --chmod=0444 \
    https://huggingface.co/northlight-ai/owlv2-multilingual-base-patch16-onnx/resolve/cbc617df45f5086f6e6ab74ba7da6cd0c89f8c33/onnx/vision_detector_quantized.onnx \
    /models/owlv2-vision-int8.onnx
ADD --checksum=sha256:c0573e3f4140c3a7c4e9cc5912bd6b26a033b46a6a8e8af26cbea262b163bcad --chmod=0444 \
    https://huggingface.co/onnx-community/siglip2-base-patch16-224-ONNX/resolve/dedd1e35000301332db9d8d769b3c0f9d5af72ad/onnx/vision_model.onnx \
    /models/siglip2-vision.onnx
COPY deploy/logos/server.py deploy/logos/test_server.py deploy/logos/prompts.npy deploy/logos/table.npz /opt/logos/
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 HOME=/tmp ORT_DISABLE_TELEMETRY=1
WORKDIR /opt/logos
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/bin/tini", "--", "/opt/logos/venv/bin/python", "/opt/logos/server.py"]

# Its test on our own pictures: a test's image, run once as a Job (the chart's
# logoTrial). The command needs ffmpeg and libheif, as the media worker does.
FROM analysis-logos AS analysis-logos-trial
USER root
RUN apt-get update \
 && apt-get install -y --no-install-recommends ffmpeg libheif-examples \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/sb-analysis /usr/local/bin/sb-analysis
COPY deploy/logos/trial.sh /opt/logos/
USER 65532:65532
ENTRYPOINT ["/usr/bin/tini", "--", "/opt/logos/trial.sh"]

# The comment classifier (D-172; docs/runbooks/analysis.md, "A small model of
# our own"): CAMeLBERT (CAMeL Lab, New York University Abu Dhabi; Apache 2.0)
# and the public sets of marked comments it learns from when it starts:
# IRAQIDSAD (BSD 2-Clause), MPOLD (Apache 2.0), and, all MIT, ArSarcasm-v2,
# iSarcasmEval and the Egyptian Arabic Hate Speech Dataset. Every file is
# pinned to a commit and its SHA-256. Another base model is another folder
# beside camelbert-da (CLASSIFY_BASE), as safetensors. PyTorch is conda-forge's
# build for processors only: PyPI's needs NVIDIA's libraries.
FROM debian:13-slim AS classify-env
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*
ADD --checksum=sha256:443d1d661dae658b6759b11202ab3f914678e4a0fff571d27c0d574182d1b520 --chmod=0555 \
    https://github.com/mamba-org/micromamba-releases/releases/download/2.10.0-0/micromamba-linux-64 \
    /usr/local/bin/micromamba
COPY deploy/classify/packages.txt /build/
RUN micromamba create --yes --no-rc --root-prefix /build/mamba --prefix /opt/classify/env --file /build/packages.txt
# One of the public sets is kept as parquet files: made a plain table here, so
# that what reads them (a wheel is a zip) stays out of the image.
ADD --checksum=sha256:f6025996736c7dd2777853f9e1621a60d8a2f8016f512e214c0fafb2689b9d0b \
    https://huggingface.co/datasets/IbrahimAmin/egyptian-arabic-hate-speech/resolve/37d89fb2f2d58bae2257a0758947044eda223237/data/train-00000-of-00001.parquet \
    /build/train.parquet
ADD --checksum=sha256:d3582c896788aafac672d55d058e776dbefda168659ab3e5fe34154a70321b17 \
    https://huggingface.co/datasets/IbrahimAmin/egyptian-arabic-hate-speech/resolve/37d89fb2f2d58bae2257a0758947044eda223237/data/test-00000-of-00001.parquet \
    /build/test.parquet
ADD --checksum=sha256:39ffeb136abed770a496e5592a464f18a07b1543e7ddb1ff6453215e179f1647 \
    https://files.pythonhosted.org/packages/0d/3e/da0560077b09e964a42c9e4ec735610aaf24e8f010aa46d33c3ef62760e1/duckdb-2.0.1-cp312-abi3-manylinux_2_27_x86_64.manylinux_2_28_x86_64.whl \
    /build/duckdb.whl
COPY deploy/classify/sets.py /build/
RUN cd /build && /opt/classify/env/bin/python -m zipfile -e duckdb.whl reader \
 && PYTHONPATH=reader /opt/classify/env/bin/python sets.py EGYPTIAN.csv train.parquet test.parquet \
 && echo "fedbf33871ff6a9a27312feebc60f335513b0a1c790d1fc157b6632141aa8fc2  EGYPTIAN.csv" | sha256sum -c - \
 && chmod 0444 EGYPTIAN.csv

FROM debian:13-slim AS analysis-classify
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates tini \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --uid 65532 --create-home --home-dir /home/nonroot nonroot \
 && mkdir -p /models/camelbert-da /models/camelbert-mix
COPY --from=classify-env /opt/classify/env /opt/classify/env
ADD --checksum=sha256:8e12a192f814543528f6b8310881dbd1a687513930d21f91aa70eb6d92be5b57 --chmod=0444 \
    https://huggingface.co/CAMeL-Lab/bert-base-arabic-camelbert-da-sentiment/resolve/53c6f0f9f64dc756eb7fbc7aeb6cc2078edf7775/config.json \
    /models/camelbert-da/config.json
ADD --checksum=sha256:3d084c6021a61a2e8dfe496ea4e0c60580b3f02ffbea214039dd17676cb2dd32 --chmod=0444 \
    https://huggingface.co/CAMeL-Lab/bert-base-arabic-camelbert-da-sentiment/resolve/53c6f0f9f64dc756eb7fbc7aeb6cc2078edf7775/model.safetensors \
    /models/camelbert-da/model.safetensors
ADD --checksum=sha256:303df45a03609e4ead04bc3dc1536d0ab19b5358db685b6f3da123d05ec200e3 --chmod=0444 \
    https://huggingface.co/CAMeL-Lab/bert-base-arabic-camelbert-da-sentiment/resolve/53c6f0f9f64dc756eb7fbc7aeb6cc2078edf7775/special_tokens_map.json \
    /models/camelbert-da/special_tokens_map.json
ADD --checksum=sha256:73f5e97ab29042bac49dc96f7b8a7a790994509bbd2fe3e9cd4f59affc46c2ce --chmod=0444 \
    https://huggingface.co/CAMeL-Lab/bert-base-arabic-camelbert-da-sentiment/resolve/53c6f0f9f64dc756eb7fbc7aeb6cc2078edf7775/tokenizer_config.json \
    /models/camelbert-da/tokenizer_config.json
ADD --checksum=sha256:1df5f8da6ad6c56153c7a974c0b149bb7a0a6e332bcfa795c99deee6c1136ce2 --chmod=0444 \
    https://huggingface.co/CAMeL-Lab/bert-base-arabic-camelbert-da-sentiment/resolve/53c6f0f9f64dc756eb7fbc7aeb6cc2078edf7775/vocab.txt \
    /models/camelbert-da/vocab.txt
# A second base to try (CLASSIFY_BASE), from the same makers under the same
# licence. Its weights as safetensors are Hugging Face's own conversion, which
# lies beside the main branch.
ADD --checksum=sha256:db65595aa025936628d4d4b5aae80ac88fd7607d3ddd28c516373f96c4ae56c2 --chmod=0444 \
    https://huggingface.co/CAMeL-Lab/bert-base-arabic-camelbert-mix/resolve/c0404c182edd81ebeda5340198fd0202fd308d57/config.json \
    /models/camelbert-mix/config.json
ADD --checksum=sha256:67deee8ea83de1cc6618d7a7bf5073d5b4655cf5b3718b7482265adaa645ae77 --chmod=0444 \
    https://huggingface.co/CAMeL-Lab/bert-base-arabic-camelbert-mix/resolve/c0404c182edd81ebeda5340198fd0202fd308d57/model.safetensors \
    /models/camelbert-mix/model.safetensors
ADD --checksum=sha256:303df45a03609e4ead04bc3dc1536d0ab19b5358db685b6f3da123d05ec200e3 --chmod=0444 \
    https://huggingface.co/CAMeL-Lab/bert-base-arabic-camelbert-mix/resolve/c0404c182edd81ebeda5340198fd0202fd308d57/special_tokens_map.json \
    /models/camelbert-mix/special_tokens_map.json
ADD --checksum=sha256:73f5e97ab29042bac49dc96f7b8a7a790994509bbd2fe3e9cd4f59affc46c2ce --chmod=0444 \
    https://huggingface.co/CAMeL-Lab/bert-base-arabic-camelbert-mix/resolve/c0404c182edd81ebeda5340198fd0202fd308d57/tokenizer_config.json \
    /models/camelbert-mix/tokenizer_config.json
ADD --checksum=sha256:1df5f8da6ad6c56153c7a974c0b149bb7a0a6e332bcfa795c99deee6c1136ce2 --chmod=0444 \
    https://huggingface.co/CAMeL-Lab/bert-base-arabic-camelbert-mix/resolve/c0404c182edd81ebeda5340198fd0202fd308d57/vocab.txt \
    /models/camelbert-mix/vocab.txt
ADD --checksum=sha256:ce490a9cc1c97227473760491ce95639d17fd67fcc0bd4c3ec1dce741a829a99 --chmod=0444 \
    https://raw.githubusercontent.com/HafedhHameed/iraqidsad/cea38682d34be03410df335f3f3a2c2511913f75/IRAQIDSAD.xlsx \
    /models/IRAQIDSAD.xlsx
ADD --checksum=sha256:5d23b0865cec1a2e5c86715e32540edb9d68fd896dc318db26925ad62832409d --chmod=0444 \
    https://raw.githubusercontent.com/shammur/Arabic-Offensive-Multi-Platform-SocialMedia-Comment-Dataset/7c5a7d23ac03adffedc907ea4a3aef5f01375c5c/data/Arabic_offensive_comment_detection_annotation_4000_selected.xlsx \
    /models/MPOLD.xlsx
ADD --checksum=sha256:1da727eb763459f436c4e61f52c6a0bc63d5300af8fcc99b5675ae4616dae04a --chmod=0444 \
    https://raw.githubusercontent.com/iabufarha/ArSarcasm-v2/eb85513e133cfc67e30aca4968fadbe2594fcb42/ArSarcasm-v2/training_data.csv \
    /models/ArSarcasm-v2-training.csv
ADD --checksum=sha256:0f0a77ba8a4a0a9370846a42a93a63244092f1fb30a909595b70e17e299bcf6c --chmod=0444 \
    https://raw.githubusercontent.com/iabufarha/ArSarcasm-v2/eb85513e133cfc67e30aca4968fadbe2594fcb42/ArSarcasm-v2/testing_data.csv \
    /models/ArSarcasm-v2-testing.csv
ADD --checksum=sha256:7a13a6ee8082c7a2f0bfd0d0e2b8bd06549ccb1feff7c013afdd509d473672f0 --chmod=0444 \
    https://raw.githubusercontent.com/iabufarha/iSarcasmEval/dfc708b53bde1bb571abfb5692f63231c2232195/train/train.Ar.csv \
    /models/iSarcasmEval.csv
COPY --from=classify-env /build/EGYPTIAN.csv /models/
COPY deploy/classify/server.py deploy/classify/test_server.py /opt/classify/
# Nothing is fetched or reported when it runs.
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 HOME=/tmp HF_HUB_OFFLINE=1 HF_HUB_DISABLE_TELEMETRY=1
WORKDIR /opt/classify
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/bin/tini", "--", "/opt/classify/env/bin/python", "/opt/classify/server.py"]

# Its test on the comments a person marked: a test's image, run once as a Job
# (the chart's classifyTrial).
FROM analysis-classify AS analysis-classify-trial
COPY --from=build /out/sb-analysis /usr/local/bin/sb-analysis
COPY deploy/classify/trial.sh /opt/classify/
ENTRYPOINT ["/usr/bin/tini", "--", "/opt/classify/trial.sh"]

# The reader of the writing in pictures (docs/runbooks/analysis.md, "Text in
# pictures: a small reader of our own"): PP-OCRv5's small models (PaddlePaddle;
# Apache 2.0), its makers' own ONNX files, each pinned to a commit and its
# SHA-256. A test's image, run once as a Job (the chart's classifyTrial, with
# this image in its place); it has the command beside the server.
FROM debian:13-slim AS analysis-ocr-trial
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates libheif-examples python3 python3-venv tini \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --uid 65532 --create-home --home-dir /home/nonroot nonroot
COPY deploy/ocr/requirements.txt /opt/ocr/requirements.txt
# The folders first: --chmod below would give them the files' mode.
RUN python3 -m venv /opt/ocr/venv \
 && /opt/ocr/venv/bin/pip install --no-cache-dir --disable-pip-version-check --no-deps -r /opt/ocr/requirements.txt \
 && mkdir -p /models/arabic /models/latin
ADD --checksum=sha256:a431985659dc921974177a95adcfbb90fd9e51989a5e04d70d0b75f597b6e61d --chmod=0444 \
    https://huggingface.co/PaddlePaddle/PP-OCRv5_mobile_det_onnx/resolve/e6f4fa85f00e168c862bc462aebca69eef9b3d3d/inference.onnx \
    /models/finder.onnx
ADD --checksum=sha256:799113ebf267fbe742deb99eb36e8d42c9ddc5291ceacf92add41b4d52a59110 --chmod=0444 \
    https://huggingface.co/PaddlePaddle/arabic_PP-OCRv5_mobile_rec_onnx/resolve/14aaedcd75825982689ecf5cd64ab33ee083215a/inference.onnx \
    /models/arabic/inference.onnx
ADD --checksum=sha256:21368419e6c016c31db55d316d59e11c128e1913e6e6fe10287084710043d3a6 --chmod=0444 \
    https://huggingface.co/PaddlePaddle/arabic_PP-OCRv5_mobile_rec_onnx/resolve/14aaedcd75825982689ecf5cd64ab33ee083215a/inference.yml \
    /models/arabic/inference.yml
ADD --checksum=sha256:7888113072263cb471b93f66dd5e2ad70548dc526fa1ace760d0d973dd121498 --chmod=0444 \
    https://huggingface.co/PaddlePaddle/latin_PP-OCRv5_mobile_rec_onnx/resolve/89d3a50e2c27e2e7cceeab0e944c25c807d5db4f/inference.onnx \
    /models/latin/inference.onnx
ADD --checksum=sha256:0bbe984570f597af3638e50bdf2e8276f3ab26a61966096538b3b0d1849f5c84 --chmod=0444 \
    https://huggingface.co/PaddlePaddle/latin_PP-OCRv5_mobile_rec_onnx/resolve/89d3a50e2c27e2e7cceeab0e944c25c807d5db4f/inference.yml \
    /models/latin/inference.yml
COPY deploy/ocr/server.py deploy/ocr/test_server.py deploy/ocr/trial.sh /opt/ocr/
COPY --from=build /out/sb-analysis /usr/local/bin/sb-analysis
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 HOME=/tmp ORT_DISABLE_TELEMETRY=1
WORKDIR /opt/ocr
USER 65532:65532
ENTRYPOINT ["/usr/bin/tini", "--", "/opt/ocr/trial.sh"]

# Ready-made topic classifiers (docs/runbooks/analysis.md, "A method for each
# task"): a test's image, run once as a Job (the chart's classifyTrial, with
# this image in its place). GLiClass (Knowledgator) with its library, and two
# models of Horizon Labs made from mmBERT (Johns Hopkins; MIT): all Apache 2.0,
# weights as safetensors only, and no code but the library's.
FROM classify-env AS topics-lib
ADD --checksum=sha256:f29c471fe373985288efa4d69f838957e7b70d729b9628fc5135e1b67e9085e9 \
    https://files.pythonhosted.org/packages/d5/fb/8aa349f460fdcf081340523dfd90d64d069384a321d61593fe3b8f4b35cb/gliclass-0.1.22-py3-none-any.whl \
    /build/gliclass.whl
RUN /opt/classify/env/bin/python -m zipfile -e /build/gliclass.whl /build/lib

FROM debian:13-slim AS analysis-topics-trial
# The folders first: --chmod below would give them the files' mode.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates tini \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --uid 65532 --create-home --home-dir /home/nonroot nonroot \
 && mkdir -p /models/gliclass-multilang-mini /models/multilingual-zeroshot-base /models/multilingual-web-topic-format-base
COPY --from=classify-env /opt/classify/env /opt/classify/env
COPY --from=topics-lib /build/lib /opt/topics/lib
ADD --checksum=sha256:b867d6af444d3de86cc1db4b6cc8dfe02aa5cff45c51282604a4680972f76d40 --chmod=0444 \
    https://huggingface.co/knowledgator/gliclass-multilang-mini/resolve/0bd888b6c3ef9fca5f0a9d407bddfbbc7623486b/added_tokens.json \
    /models/gliclass-multilang-mini/added_tokens.json
ADD --checksum=sha256:3277f133289a26eb34f75f3b99c5739321827b6361c83974d2e4eca13b988aae --chmod=0444 \
    https://huggingface.co/knowledgator/gliclass-multilang-mini/resolve/0bd888b6c3ef9fca5f0a9d407bddfbbc7623486b/config.json \
    /models/gliclass-multilang-mini/config.json
ADD --checksum=sha256:440d8f17603d3e6f7d13a4fe7ffa7e9ef2c5a2581cceccb2f643334b92c8aea8 --chmod=0444 \
    https://huggingface.co/knowledgator/gliclass-multilang-mini/resolve/0bd888b6c3ef9fca5f0a9d407bddfbbc7623486b/model.safetensors \
    /models/gliclass-multilang-mini/model.safetensors
ADD --checksum=sha256:b2f1b2f15f29a6b6d9d6ea4eca1675d2c231a71477f151d48f79cc83a625ba21 --chmod=0444 \
    https://huggingface.co/knowledgator/gliclass-multilang-mini/resolve/0bd888b6c3ef9fca5f0a9d407bddfbbc7623486b/special_tokens_map.json \
    /models/gliclass-multilang-mini/special_tokens_map.json
ADD --checksum=sha256:77e1661635eafe733781f83318eececcdf1190bc4c3199b32e5abb9def39daf4 --chmod=0444 \
    https://huggingface.co/knowledgator/gliclass-multilang-mini/resolve/0bd888b6c3ef9fca5f0a9d407bddfbbc7623486b/tokenizer.json \
    /models/gliclass-multilang-mini/tokenizer.json
ADD --checksum=sha256:9e1c2981880005bda229880ee44131d94d50e3dc620347ac3896a87fdaef2698 --chmod=0444 \
    https://huggingface.co/knowledgator/gliclass-multilang-mini/resolve/0bd888b6c3ef9fca5f0a9d407bddfbbc7623486b/tokenizer_config.json \
    /models/gliclass-multilang-mini/tokenizer_config.json
ADD --checksum=sha256:09f183ae5beb2e4834f892b7dcd408351c3da902c9e8cdca12fadb62ab12281b --chmod=0444 \
    https://huggingface.co/Horizon-Labs/multilingual-zeroshot-base/resolve/1076355db51e8e49e518d08fefc97e006afbaa07/config.json \
    /models/multilingual-zeroshot-base/config.json
ADD --checksum=sha256:9c3f0e6138983c703a30a95e006b881225af39463b9f8cd5532e71999b1a1e73 --chmod=0444 \
    https://huggingface.co/Horizon-Labs/multilingual-zeroshot-base/resolve/1076355db51e8e49e518d08fefc97e006afbaa07/model.safetensors \
    /models/multilingual-zeroshot-base/model.safetensors
ADD --checksum=sha256:baec30ea10906f16adb8c18af7a34023002c1746542612b8b41c9f09e1351351 --chmod=0444 \
    https://huggingface.co/Horizon-Labs/multilingual-zeroshot-base/resolve/1076355db51e8e49e518d08fefc97e006afbaa07/special_tokens_map.json \
    /models/multilingual-zeroshot-base/special_tokens_map.json
ADD --checksum=sha256:aebee76d0312011b0d73b08a255d4d11d25c83e9639324870c7b916ea102e13e --chmod=0444 \
    https://huggingface.co/Horizon-Labs/multilingual-zeroshot-base/resolve/1076355db51e8e49e518d08fefc97e006afbaa07/tokenizer.json \
    /models/multilingual-zeroshot-base/tokenizer.json
ADD --checksum=sha256:1d2f82c1341a79748e00efe82e67690f99d00b3c2a894f2b23128fd9d3519da3 --chmod=0444 \
    https://huggingface.co/Horizon-Labs/multilingual-zeroshot-base/resolve/1076355db51e8e49e518d08fefc97e006afbaa07/tokenizer_config.json \
    /models/multilingual-zeroshot-base/tokenizer_config.json
ADD --checksum=sha256:ac9da5d0324a2487506211748cd0b509596ff2c6eaa58e1073bef5cb2361c5af --chmod=0444 \
    https://huggingface.co/Horizon-Labs/multilingual-web-topic-format-base/resolve/51c7a05bca8cd79742a48c9ea4666402fb17dd80/config.json \
    /models/multilingual-web-topic-format-base/config.json
ADD --checksum=sha256:12e56e1ae6a5094a1b759eaf67298cb5fcbfb7be2c95d716e56060aa140146e0 --chmod=0444 \
    https://huggingface.co/Horizon-Labs/multilingual-web-topic-format-base/resolve/51c7a05bca8cd79742a48c9ea4666402fb17dd80/model.safetensors \
    /models/multilingual-web-topic-format-base/model.safetensors
ADD --checksum=sha256:baec30ea10906f16adb8c18af7a34023002c1746542612b8b41c9f09e1351351 --chmod=0444 \
    https://huggingface.co/Horizon-Labs/multilingual-web-topic-format-base/resolve/51c7a05bca8cd79742a48c9ea4666402fb17dd80/special_tokens_map.json \
    /models/multilingual-web-topic-format-base/special_tokens_map.json
ADD --checksum=sha256:f34b44a6dc8a0eef651bfa10e8325057530152606a69d9c3b6ae02efb1558f0a --chmod=0444 \
    https://huggingface.co/Horizon-Labs/multilingual-web-topic-format-base/resolve/51c7a05bca8cd79742a48c9ea4666402fb17dd80/tokenizer.json \
    /models/multilingual-web-topic-format-base/tokenizer.json
ADD --checksum=sha256:1d2f82c1341a79748e00efe82e67690f99d00b3c2a894f2b23128fd9d3519da3 --chmod=0444 \
    https://huggingface.co/Horizon-Labs/multilingual-web-topic-format-base/resolve/51c7a05bca8cd79742a48c9ea4666402fb17dd80/tokenizer_config.json \
    /models/multilingual-web-topic-format-base/tokenizer_config.json
COPY deploy/topics/server.py deploy/topics/test_server.py deploy/topics/trial.sh /opt/topics/
COPY --from=build /out/sb-analysis /usr/local/bin/sb-analysis
# Nothing is fetched or reported when it runs.
ENV PYTHONPATH=/opt/topics/lib PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 HOME=/tmp HF_HUB_OFFLINE=1 HF_HUB_DISABLE_TELEMETRY=1
WORKDIR /opt/topics
USER 65532:65532
ENTRYPOINT ["/usr/bin/tini", "--", "/opt/topics/trial.sh"]

FROM gcr.io/distroless/static-debian12:nonroot AS sb-analysis
COPY --from=build /out/ /usr/local/bin/
USER nonroot:nonroot
EXPOSE 9090
ENTRYPOINT ["/usr/local/bin/sb-analysis"]
