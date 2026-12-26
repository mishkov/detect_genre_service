# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.26.12-bookworm AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -o /out/detect-genre-service .

FROM python:3.12.16-slim-bookworm
ENV PYTHONDONTWRITEBYTECODE=1 \
    GENRE_LISTEN_ADDR=0.0.0.0:8080 \
    GENRE_MODEL_DIR=/models \
    GENRE_PYTHON=python3.12 \
    GENRE_WORKER_SCRIPT=/app/model/worker.py
RUN apt-get update \
    && apt-get install -y --no-install-recommends ffmpeg libgomp1 \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY model/requirements.txt ./model/
RUN python -m pip install --no-cache-dir --only-binary=:all: -r model/requirements.txt
COPY model/worker.py ./model/
COPY --from=build /out/detect-genre-service /usr/local/bin/
USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["detect-genre-service"]
