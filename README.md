# detect-genre-service

A standalone, stateless HTTP service for Esketit Music. It takes audio encoded as MP3, AAC, FLAC, or PCM and returns ranked Discogs genre and style suggestions. Esketit submits tracks in the background, retains pending work, schedules retries, and saves track-to-genre relationships.

## Install on the VPS

Run these commands on an Ubuntu 24.04 x86-64 VPS.

```bash
sudo apt update &&
  sudo apt install -y docker.io docker-buildx docker-compose-v2 git python3 curl openssl &&
  git clone https://github.com/mishkov/detect_genre_service.git &&
  cd detect_genre_service &&
  sudo ./deploy/compose.sh install
```

The installer downloads and verifies missing [model files](#model-files-and-runtime) and saves a shared token in `.env` on the first run. It pulls `ghcr.io/mishkov/detect-genre-service:latest` and waits for the models to be ready. Use `install --build` to build from the checkout.

For a private package, sign in first with `sudo docker login ghcr.io`. [GHCR authentication](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry#authenticating-to-the-container-registry)

### Connect the Esketit backend

For a same-VPS setup, install the Esketit backend first. The detector installer joins the backend's existing Docker network.

Add these settings to the backend's environment. The backend's Compose installer uses `/opt/esketit-compose/server.env` by default. If you set `ESKETIT_COMPOSE_DIR`, edit `server.env` in that directory.

```dotenv
GENRE_SERVICE_URL=http://detect-genre-service:8080
GENRE_SERVICE_TOKEN=<token from the detector's .env>
```

For a Compose deployment, rerun the installer from the backend checkout with your existing public address to apply the settings.

```bash
sudo ./deploy/compose.sh install music.example.com
```

The detector listens on port 8080 inside Docker. If you installed it first, rerun the detector's `install` after the backend is up. Backend deployments with a custom Compose project name can join the detector's fallback bridge using the backend's `--genre-network` option. For a detector on a separate host, set `GENRE_SERVICE_URL` to its private HTTPS base URL.

### Status and updates

```bash
sudo ./deploy/compose.sh status
sudo ./deploy/compose.sh update
```

Pushes to `main` trigger GitHub Actions to publish a Linux x86-64 image tagged `sha-<commit>` and update `latest` for the current tip of `main`. Set `GENRE_IMAGE` in `.env` to deploy a specific tag, or use `update --build` to rebuild from the checkout. Use `sudo docker compose logs --tail=100` to read logs and `sudo docker compose stop` to stop the detector.

### Sentry error reporting

Set `SENTRY_DSN` in the detector's `.env` to the client DSN from the [detect-genre-service project](https://mishel.sentry.io/settings/projects/detect-genre-service/keys/). Docker Compose gives the detector outbound HTTPS access through its own bridge. If the VPS filters egress, allow TCP 443 to the DSN hostname.

Events cover service startup failures, request panics, temporary storage and decoding errors, analysis timeouts, worker exceptions, and unexpected worker exits. The detector sends a lifecycle log on startup and samples `POST /v1/detect-genre` traces. Telemetry includes operation names and stack locations. Audio, request URLs and headers, and Python exception messages stay out of Sentry.

Set `SENTRY_RELEASE` to the deployed revision, for example `detect-genre-service@<git-sha>`. The Compose environment defaults to `production` and samples 10% of inference traces. Native runs default to `development` and sample every inference trace. Set `SENTRY_TRACES_SAMPLE_RATE=0` to disable tracing or leave `SENTRY_DSN` empty to disable Sentry.

## Model files and runtime

The production image pins Go **1.26.12**, Python **3.12.16** on Debian 12, and `essentia-tensorflow` **2.1b6.dev1389** with its bundled TensorFlow runtime. FFmpeg comes from Debian 12's package repositories and performs bounded audio decoding. The Compose target is `linux/amd64`, matching the published Linux Essentia wheel. See the [Essentia wheel release](https://pypi.org/project/essentia-tensorflow/2.1b6.dev1389/).

The public weights use **CC BY-NC-SA 4.0** for noncommercial use. For commercial use, obtain a proprietary license from UPF's Music Technology Group and put all three files in `models/` before running `install`. Set `GENRE_MODELS_PATH` in `.env` to use another directory. The installer reuses files already present. Ensure supplied files are readable by container UID `10001`. Essentia's library has separate licensing terms. [Essentia licensing](https://essentia.upf.edu/licensing_information.html)

| File | Version | SHA-256 of the public release |
| --- | --- | --- |
| [`discogs-effnet-bs64-1.pb`](https://essentia.upf.edu/models/music-style-classification/discogs-effnet/discogs-effnet-bs64-1.pb) | 1 | `3ed9af50d5367c0b9c795b294b00e7599e4943244f4cbd376869f3bfc87721b1` |
| [`genre_discogs400-discogs-effnet-1.pb`](https://essentia.upf.edu/models/classification-heads/genre_discogs400/genre_discogs400-discogs-effnet-1.pb) | 1 | `3885ba078a35249af94b8e5e4247689afac40deca4401a4bc888daf5a579c01c` |
| [`genre_discogs400-discogs-effnet-1.json`](https://essentia.upf.edu/models/classification-heads/genre_discogs400/genre_discogs400-discogs-effnet-1.json) | 1 | `2d367319d9b782ffa10f69abf0e805b3ac4e10899025e5bdbaceda3919b243e0` |

### Preprocessing and scores

Go reserves a model slot before reading the body. The temporary upload has no file extension. FFmpeg identifies the container from the uploaded bytes, using explicit demuxer, audio decoder, and local-file protocol allowlists. Before decoding, Go strips a recognized Lyrics3 v2 trailer only when FFmpeg confirms that the upload is an MP3, including any ID3v1 tag that follows it. See the [Lyrics3 v2 specification](https://id3.org/Lyrics3v2).

FFmpeg strictly decodes the first audio stream to temporary signed 32-bit little-endian PCM WAV at the source rate and channel count, without an intermediate lossy encoding. Output is capped at the configured maximum duration plus one second to detect over-limit audio. The worker checks the WAV sample count and rejects over-limit uploads before running the model. Essentia's `MonoLoader` converts PCM to mono at 16 kHz with `resampleQuality=4`. Discogs-EffNet produces patch embeddings from `PartitionedCall:1`. The classifier reads those embeddings at `serving_default_model_Placeholder` and returns per-patch scores at `PartitionedCall:0`. These follow the [official Essentia inference example](https://essentia.upf.edu/models.html#genre-discogs400).

Each label's track score is the arithmetic mean of its scores across the patches that Essentia emits. The model uses 128-frame patches, a 62-frame hop, and discards incomplete trailing patches. Scores are in `[0, 1]` and can sum to more than one across labels. The service sorts all 400 labels by descending score with ties in metadata order, preserving the full `Genre---Style` strings. Each local worker loads and warms both graphs on startup and holds them in memory across requests.

## HTTP API

`GET /healthz` returns `200` with `status: "ready"` and `model_version` once a worker has loaded both graphs and completed warm-up. It returns `503` if no worker is ready. A busy but working model still reports ready. This endpoint requires no token.

`POST /v1/detect-genre` takes raw audio file bytes. Set `Authorization: Bearer <token>` and one of the following supported Content-Type values:

| Audio format | Content-Type |
| --- | --- |
| MP3 (MPEG Layer III) | `audio/mpeg`, `audio/mp3` |
| AAC in M4A/MP4 | `audio/mp4`, `audio/m4a`, `audio/x-m4a` |
| Raw AAC (ADTS) | `audio/aac`, `audio/x-aac` |
| FLAC | `audio/flac`, `audio/x-flac` |
| PCM in WAV | `audio/wav`, `audio/x-wav`, `audio/wave`, `audio/vnd.wave` |

Existing clients can continue sending `Content-Type: audio/mpeg` for any supported format. The header and filename do not select the decoder, and a mismatch between an accepted Content-Type and the actual supported audio is allowed. Send the original file bytes, not multipart data or a compressed HTTP request body.

The allowed FFmpeg demuxers are MP3, AAC (ADTS), FLAC, WAV, and the shared MOV/MP4/M4A demuxer (including its 3GP, 3G2 and MJ2 aliases). Allowed audio codecs are MP3, AAC, FLAC, and linear PCM (8-bit, signed 16/24/32/64-bit integers, and 32/64-bit floats, including the supported big-endian variants). Other codecs such as ALAC, Opus, and Vorbis, other containers such as Ogg, and headerless PCM are not supported. Requests require at least 2.1 seconds of decodable audio.

An abbreviated response looks like this.

```json
{
  "model_version": "discogs-effnet-bs64-1+genre_discogs400-discogs-effnet-1",
  "genres": [
    {"label": "Electronic---Deep House", "score": 0.63},
    {"label": "Electronic---House", "score": 0.51}
  ]
}
```

Errors use `{"error":{"code":"…","message":"…"}}`.

| Status | Error code | Meaning |
| --- | --- | --- |
| 400 | `empty_body`, `invalid_body` | Empty or unreadable request body |
| 401 | `unauthorized` | Missing or invalid bearer token |
| 408 | `upload_timeout` | Upload exceeded the request deadline |
| 413 | `input_too_large`, `audio_too_long` | Upload byte limit or decoded duration limit exceeded |
| 415 | `unsupported_media_type` | Missing or unsupported Content-Type, or non-identity Content-Encoding |
| 422 | `invalid_audio`, `audio_too_short` | Undecodable audio, unsupported codec or container, or insufficient decoded audio |
| 500 | `internal_error` | Local decoder or temporary storage failure |
| 503 | `busy`, `model_unavailable` | All workers occupied, warming up, or unavailable. Retry after the number of seconds in `Retry-After`. |
| 504 | `analysis_timeout` | Decoding or inference exceeded the request deadline |

The timeout covers upload, decoding, and inference. When an active inference expires or its client disconnects, Go terminates the worker and starts a fresh one. A failed worker is restarted by the detector. Pending analyses live in Esketit.

### Configuration

Set Compose overrides in `.env`. The required token is checked at startup and validated before the detector reads any request body. The detector keeps tokens and audio bytes out of its logs.

| Variable | Default | Purpose |
| --- | --- | --- |
| `GENRE_SERVICE_TOKEN` | Required | Shared bearer secret |
| `GENRE_CONCURRENCY` | `1` | Number of independent model workers and active request slots |
| `GENRE_MAX_INPUT_BYTES` | `33554432` | Maximum uploaded audio file size, 32 MiB |
| `GENRE_MAX_AUDIO_SECONDS` | `600` | Maximum decoded duration in seconds |
| `GENRE_REQUEST_TIMEOUT_SECONDS` | `120` | Whole-request processing deadline |
| `GENRE_MODEL_STARTUP_TIMEOUT_SECONDS` | `90` | Time allowed per worker warm-up |
| `GENRE_RETRY_AFTER_SECONDS` | `5` | Retry delay returned with `503` |
| `GENRE_MODELS_PATH` | `./models` | Host path to the model directory |
| `GENRE_CPUS` | `2.0` | Container CPU limit |
| `GENRE_MEMORY_LIMIT` | `3g` | Container memory limit |
| `GENRE_TMPFS_SIZE` | `512m` | Container temporary storage limit |

Compose uses `GENRE_MEMORY_LIMIT` for both `mem_limit` and `memswap_limit`, which disables swap for the detector container. The host can use swap for other services. See [Docker's swap limits](https://docs.docker.com/engine/containers/resource_constraints/#prevent-a-container-from-using-swap).

Each extra slot loads another copy of both models and can hold another upload and decoded WAV. PCM uses 4 bytes per sample per channel (for example, 384,000 bytes per second for 48 kHz stereo or 768,000 bytes per second for 96 kHz stereo). High-sample-rate or multichannel recordings can therefore require more temporary storage than MP3, even within the same upload and duration limits. Size temporary storage for uploads and PCM together when increasing concurrency or duration or analyzing such recordings. The temporary filesystem counts toward the container memory limit.

## Build, test, and run locally

Run the Go checks from the repository root with Go 1.26 or later.

```sh
go build -o bin/detect-genre-service .
go test -race ./...
go vet ./...
```

The default test suite uses a stub for inference and exercises authorization, successful responses, invalid and oversized requests, duration and timeout error mapping, and early overload responses on a real HTTP connection. With FFmpeg on the path, it also generates and decodes MP3, FLAC, M4A/AAC, raw AAC and 24-bit PCM WAV tone fixtures, checks the PCM output and duration cap, mismatched MIME types and filenames, Lyrics3 handling, embedded cover art, and rejection of unsupported formats and codecs. The FFmpeg integration tests are skipped if FFmpeg is unavailable.

With the model files in `models/`, Python 3.12 with a matching Essentia wheel, and FFmpeg on the path, run the opt-in end-to-end test. It synthesizes its own short tones in all five supported containers and checks health, the ranked results against all 400 metadata labels, trailing Lyrics3 metadata, malformed audio, duration limits, and repeat inference. All formats are sent with the legacy `audio/mpeg` Content-Type.

```sh
python3.12 -m venv .venv
.venv/bin/python -m pip install --only-binary=:all: -r model/requirements.txt
GENRE_REAL_MODEL_TEST=1 GENRE_PYTHON="$PWD/.venv/bin/python" go test -race -v -run '^TestRealModel$' .
```

To run natively, load the generated `.env` from the installation steps and start the binary. The native app defaults to `127.0.0.1:8080` and `models/`. Use `GENRE_LISTEN_ADDR` or `GENRE_MODEL_DIR` to override those defaults.

```sh
set -a
. ./.env
set +a
GENRE_PYTHON="$PWD/.venv/bin/python" ./bin/detect-genre-service
```

In another terminal from this directory, load the same `.env` and send a generated non-musical tone over loopback.

```sh
set -a
. ./.env
set +a
mkdir -p .smoke
ffmpeg -v error -f lavfi -i sine=frequency=440:sample_rate=44100:duration=5 \
  -ac 2 -c:a libmp3lame -y .smoke/tone.mp3
curl -fsS http://127.0.0.1:8080/healthz
curl -fsS -H "Authorization: Bearer $GENRE_SERVICE_TOKEN" -H 'Content-Type: audio/mpeg' \
  --data-binary @.smoke/tone.mp3 http://127.0.0.1:8080/v1/detect-genre
```

To build the image and smoke test it on the private network, run the following. The MP3 fixture can be the generated tone above or another MP3 you are authorized to use.

```sh
./deploy/compose.sh install --build
docker compose exec -T detect-genre-service python3.12 -c '
import json, os, sys, urllib.request
r = urllib.request.Request(
    "http://127.0.0.1:8080/v1/detect-genre",
    data=sys.stdin.buffer.read(),
    headers={"Content-Type": "audio/mpeg", "Authorization": "Bearer " + os.environ["GENRE_SERVICE_TOKEN"]},
)
with urllib.request.urlopen(r, timeout=130) as response:
    result = json.load(response)
genres = result["genres"]
assert len(genres) == 400
assert all(a["score"] >= b["score"] for a, b in zip(genres, genres[1:]))
print(result["model_version"], len(genres), "ranked labels")
' < .smoke/tone.mp3
```
