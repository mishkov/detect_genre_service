#!/usr/bin/env bash
set -euo pipefail

usage() {
  printf 'Usage: %s install [--build] | update [--build] | status\n' "$0" >&2
  exit 2
}

download_model() (
  model_path=$1
  expected_sha256=$2
  filename=${model_path##*/}
  destination="$model_dir/$filename"

  if [[ -f "$destination" && -s "$destination" ]]; then
    return
  fi
  if [[ -e "$destination" || -L "$destination" ]]; then
    printf 'Expected a nonempty model file at %s\n' "$destination" >&2
    return 1
  fi

  staging=$(mktemp -d "$model_dir/.download.XXXXXXXX")
  temporary="$staging/$filename"
  trap 'rm -f -- "$temporary"; rmdir -- "$staging"' EXIT

  printf 'Downloading %s from Essentia\n' "$filename"
  curl -q --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
    --retry 3 --connect-timeout 15 --max-time 180 --output "$temporary" \
    "https://essentia.upf.edu/models/$model_path"
  checksum=$(openssl dgst -sha256 -r < "$temporary")
  if [[ ${checksum%% *} != "$expected_sha256" ]]; then
    printf 'SHA-256 mismatch for %s\n' "$filename" >&2
    return 1
  fi

  chmod 644 "$temporary"
  mv -n -- "$temporary" "$model_dir/"
)

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

action=${1:-}
case "$action" in
  install|update)
    if [[ $# -gt 2 || ( $# -eq 2 && $2 != --build ) ]]; then
      usage
    fi
    ;;
  status)
    [[ $# -eq 1 ]] || usage
    exec docker compose ps --all
    ;;
  *) usage ;;
esac

if [[ "$action" == install ]]; then
  if [[ ! -e .env ]]; then
    token=$(openssl rand -hex 32)
    (umask 077; set -o noclobber; printf 'GENRE_SERVICE_TOKEN=%s\n' "$token" > .env)
  fi

  model_dir=$(docker compose config --format json detect-genre-service | python3 -c '
import json
import sys

service = json.load(sys.stdin)["services"]["detect-genre-service"]
for volume in service.get("volumes", []):
    if volume["type"] == "bind" and volume["target"] == "/models":
        # Compose escapes literal dollar signs in rendered configuration.
        print(volume["source"].replace("$$", "$"))
        break
else:
    sys.exit("The detector needs a host directory mounted at /models.")
')
  (umask 022; mkdir -p -- "$model_dir")
  download_model music-style-classification/discogs-effnet/discogs-effnet-bs64-1.pb \
    3ed9af50d5367c0b9c795b294b00e7599e4943244f4cbd376869f3bfc87721b1
  download_model classification-heads/genre_discogs400/genre_discogs400-discogs-effnet-1.pb \
    3885ba078a35249af94b8e5e4247689afac40deca4401a4bc888daf5a579c01c
  download_model classification-heads/genre_discogs400/genre_discogs400-discogs-effnet-1.json \
    2d367319d9b782ffa10f69abf0e805b3ac4e10899025e5bdbaceda3919b243e0
fi

shared_network=esketit-genre
if docker network inspect esketit-music_default >/dev/null 2>&1; then
  shared_network=esketit-music_default
elif ! docker network inspect "$shared_network" >/dev/null 2>&1; then
  docker network create --internal "$shared_network" >/dev/null ||
    docker network inspect "$shared_network" >/dev/null
fi
export GENRE_COMPOSE_NETWORK="$shared_network"

if [[ ${2:-} == --build ]]; then
  export GENRE_IMAGE=detect-genre-service:local
  docker compose build --pull
else
  docker compose pull --policy always
fi

exec docker compose up -d --no-build --pull never --wait --wait-timeout 180
