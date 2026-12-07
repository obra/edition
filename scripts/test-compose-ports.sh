#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
unset EDITION_HOST_IP EDITION_PORT

check_mapping() {
  docker compose -f compose.yaml --env-file /dev/null config --format json |
    jq -e --arg address "$1" --arg port "$2" '
      .services.edition.ports | length == 1 and
      (.[0] | .host_ip == $address and .published == $port and .target == 8080 and .protocol == "tcp")'
}

check_mapping 127.0.0.1 8080
EDITION_HOST_IP=192.0.2.10 EDITION_PORT=9090 check_mapping 192.0.2.10 9090
