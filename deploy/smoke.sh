#!/usr/bin/env bash
set -euo pipefail
id=$(docker run -d -p 127.0.0.1::8790 "$1")
trap 'docker rm -f "$id" >/dev/null' EXIT
url=http://$(docker port "$id" 8790/tcp)
curl -fsS --retry 10 --retry-connrefused --retry-delay 1 "$url/api/v1/health" | grep -q '"ok"'
curl -fsS "$url/" >/dev/null
test "$(curl -s -o /dev/null -w '%{http_code}' "$url/api/v1/conversations")" = 401
docker exec "$id" test -s /workspace/.aura/token
if docker logs "$id" 2>&1 | grep -E 'Open PWA|#token=' >/dev/null; then exit 1; fi
