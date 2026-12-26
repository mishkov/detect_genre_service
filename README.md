# detect-genre-service

A standalone, stateless HTTP service for Esketit Music. It takes an MP3 and returns ranked Discogs genre and style suggestions. Esketit submits tracks in the background, retains pending work, schedules retries, and saves track-to-genre relationships.

## Install on the VPS

Use Docker Engine with Docker Compose v2 on a Linux x86-64 host. Place this checkout at `/opt/detect-genre-service` and run the commands below from that directory.

1. Put the three version-1 model files listed below in `models/`, readable by container UID `10001`. Use `GENRE_MODELS_PATH` in `.env` to mount a different host directory.
2. Create the private network and generate the integration secret once. This preserves an existing `.env`. Store the generated value in Esketit's environment file as described below.

   ```sh
   docker network inspect esketit-genre >/dev/null 2>&1 ||
     docker network create --internal esketit-genre

   if [ ! -e .env ]; then
     (umask 077; set -C
      token=$(openssl rand -hex 32) &&
        printf 'GENRE_SERVICE_TOKEN=%s\n' "$token" > .env)
   fi
   ```

3. Build and start the detector, waiting for the model health check to pass.

   ```sh
   docker compose up -d --build --wait --wait-timeout 180
   ```

The Compose service listens on port 8080 inside the `esketit-genre` bridge. It publishes zero host ports and needs no Caddy configuration. Compose mounts the weights read-only, runs the process as a non-root user, and puts uploads and temporary PCM on a memory-backed filesystem. Keep `.env` across restarts and upgrades.

### Operate the detector independently

| Action | Command |
| --- | --- |
| Start an existing installation | `docker compose up -d --wait --wait-timeout 180` |
| Check container and model readiness | `docker compose ps` |
| Read logs | `docker compose logs --tail=100 detect-genre-service` |
| Stop | `docker compose stop` |
| Remove detector containers | `docker compose down` |
| Deploy an updated checkout | `docker compose build --pull && docker compose up -d --wait --wait-timeout 180` |

The shared bridge is external to this Compose project and survives `docker compose down`. If Esketit has joined it, keep the bridge in place even when the detector is absent.

### Sentry error reporting

Set `SENTRY_DSN` in the detector's `.env` to the client DSN from the [detect-genre-service project](https://mishel.sentry.io/settings/projects/detect-genre-service/keys/). Docker Compose gives the detector outbound HTTPS access through its own bridge. If the VPS filters egress, allow TCP 443 to the DSN hostname.

Events cover service startup failures, request panics, temporary storage and decoding errors, analysis timeouts, worker exceptions, and unexpected worker exits. The detector sends a lifecycle log on startup and samples `POST /v1/detect-genre` traces. Telemetry includes operation names and stack locations. Audio, request URLs and headers, and Python exception messages stay out of Sentry.

Set `SENTRY_RELEASE` to the deployed revision, for example `detect-genre-service@<git-sha>`. The Compose environment defaults to `production` and samples 10% of inference traces. Native runs default to `development` and sample every inference trace. Set `SENTRY_TRACES_SAMPLE_RATE=0` to disable tracing or leave `SENTRY_DSN` empty to disable Sentry.

### Esketit backend settings

Set these in `/opt/esketit-compose/server.env` and apply them using Esketit's normal deployment workflow. Use the actual value from the detector's `.env` and restrict access to both files.

```dotenv
GENRE_SERVICE_URL=http://detect-genre-service:8080
GENRE_SERVICE_TOKEN=<same generated secret as the detector>
```

`GENRE_SERVICE_URL` is the base URL. Esketit sends inference to `/v1/detect-genre`. Attach the main API container to the external bridge **in addition to** its existing networks. For example, if the Compose service is named `api` and normally uses the default network, its Compose configuration includes the following.

```yaml
services:
  api:
    networks:
      - default
      - esketit-genre
networks:
  esketit-genre:
    external: true
    name: esketit-genre
```

Create the bridge before applying that configuration, even if the detector will be installed later. Keep Esketit's startup, releases, public health check, playback, and uploads independent of inference. Only the background analysis path should call this service. The detector accepts work immediately when it has capacity, returns retryable errors when it cannot take work, and stores no jobs or results. Esketit keeps pending work on connection failures, timeouts, and transient responses, respects `Retry-After` on `503`, and resumes processing when the detector returns. The backend can later use a private HTTPS base URL for a detector on a separate host.

## Model files and runtime

The production image pins Go **1.26.12**, Python **3.12.16** on Debian 12, and `essentia-tensorflow` **2.1b6.dev1389** with its bundled TensorFlow runtime. FFmpeg comes from Debian 12's package repositories and performs bounded MP3 decoding. The Compose target is `linux/amd64`, matching the published Linux Essentia wheel. See the [Essentia wheel release](https://pypi.org/project/essentia-tensorflow/2.1b6.dev1389/).

The publicly available model weights are licensed **CC BY-NC-SA 4.0** for noncommercial use. Obtain a proprietary license from UPF's Music Technology Group for commercial use. Essentia's library has separate AGPLv3 and proprietary licensing terms. The weights and metadata are supplied at deployment time. See [Essentia licensing](https://essentia.upf.edu/licensing_information.html).

| File | Version | SHA-256 of the public release |
| --- | --- | --- |
| `discogs-effnet-bs64-1.pb` | 1 | `3ed9af50d5367c0b9c795b294b00e7599e4943244f4cbd376869f3bfc87721b1` |
| `genre_discogs400-discogs-effnet-1.pb` | 1 | `3885ba078a35249af94b8e5e4247689afac40deca4401a4bc888daf5a579c01c` |
| `genre_discogs400-discogs-effnet-1.json` | 1 | `2d367319d9b782ffa10f69abf0e805b3ac4e10899025e5bdbaceda3919b243e0` |

For a noncommercial local test, download the official files as follows.

```sh
mkdir -p models
curl -fL -o models/discogs-effnet-bs64-1.pb \
  https://essentia.upf.edu/models/music-style-classification/discogs-effnet/discogs-effnet-bs64-1.pb
curl -fL -o models/genre_discogs400-discogs-effnet-1.pb \
  https://essentia.upf.edu/models/classification-heads/genre_discogs400/genre_discogs400-discogs-effnet-1.pb
curl -fL -o models/genre_discogs400-discogs-effnet-1.json \
  https://essentia.upf.edu/models/classification-heads/genre_discogs400/genre_discogs400-discogs-effnet-1.json
```

### Preprocessing and scores

Go reserves a model slot before reading the body. Before decoding, it strips a recognized Lyrics3 v2 trailer from the temporary upload, including any ID3v1 tag that follows it. See the [Lyrics3 v2 specification](https://id3.org/Lyrics3v2).

FFmpeg decodes MPEG Layer III to temporary 32-bit PCM WAV at the source rate and channel count, capped at the configured maximum duration plus one second to detect over-limit audio. The worker checks the WAV sample count and rejects over-limit uploads before running the model. Essentia's `MonoLoader` converts PCM to mono at 16 kHz with `resampleQuality=4`. Discogs-EffNet produces patch embeddings from `PartitionedCall:1`. The classifier reads those embeddings at `serving_default_model_Placeholder` and returns per-patch scores at `PartitionedCall:0`. These follow the [official Essentia inference example](https://essentia.upf.edu/models.html#genre-discogs400).

Each label's track score is the arithmetic mean of its scores across the patches that Essentia emits. The model uses 128-frame patches, a 62-frame hop, and discards incomplete trailing patches. Scores are in `[0, 1]` and can sum to more than one across labels. The service sorts all 400 labels by descending score with ties in metadata order, preserving the full `Genre---Style` strings. Each local worker loads and warms both graphs on startup and holds them in memory across requests.

## HTTP API

`GET /healthz` returns `200` with `status: "ready"` and `model_version` once a worker has loaded both graphs and completed warm-up. It returns `503` if no worker is ready. A busy but working model still reports ready. This endpoint requires no token.

`POST /v1/detect-genre` takes raw MP3 bytes. Set `Content-Type: audio/mpeg` and `Authorization: Bearer <token>`. Requests require at least 2.1 seconds of decodable audio. An abbreviated response looks like this.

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
| 415 | `unsupported_media_type` | Expected raw `audio/mpeg` |
| 422 | `invalid_audio`, `audio_too_short` | Undecodable MP3, unsupported codec, or insufficient decoded audio |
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
| `GENRE_MAX_INPUT_BYTES` | `33554432` | Maximum MP3 size, 32 MiB |
| `GENRE_MAX_AUDIO_SECONDS` | `600` | Maximum decoded duration in seconds |
| `GENRE_REQUEST_TIMEOUT_SECONDS` | `120` | Whole-request processing deadline |
| `GENRE_MODEL_STARTUP_TIMEOUT_SECONDS` | `90` | Time allowed per worker warm-up |
| `GENRE_RETRY_AFTER_SECONDS` | `5` | Retry delay returned with `503` |
| `GENRE_MODELS_PATH` | `./models` | Host path to the model directory |
| `GENRE_CPUS` | `2.0` | Container CPU limit |
| `GENRE_MEMORY_LIMIT` | `3g` | Container memory limit |
| `GENRE_TMPFS_SIZE` | `512m` | Container temporary storage limit |

Each extra slot loads another copy of both models and can hold another upload and decoded WAV. At maximum stereo MP3 sample rate, PCM uses up to 384,000 bytes per decoded second per slot. Size temporary storage for uploads and PCM together when increasing concurrency or duration. The temporary filesystem counts toward the container memory limit.

## Build, test, and run locally

Run the Go checks from the repository root with Go 1.26 or later.

```sh
go build -o bin/detect-genre-service .
go test -race ./...
go vet ./...
```

The default test suite uses a stub for inference and exercises authorization, successful responses, invalid and oversized requests, duration and timeout error mapping, and early overload responses on a real HTTP connection.

With the model files in `models/`, Python 3.12 with a matching Essentia wheel, and FFmpeg on the path, run the opt-in end-to-end test. It synthesizes its own short MP3 tones and checks health, the ranked results against all 400 metadata labels, trailing Lyrics3 metadata, malformed audio, duration limits, and repeat inference.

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

To build the image and smoke test it without exposing a host port, complete the VPS prerequisites above in this checkout, then run the following. The MP3 fixture can be the generated tone above or another MP3 you are authorized to use.

```sh
docker compose build
docker compose up -d --wait --wait-timeout 180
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
