#!/usr/bin/env bash
# Tests how nginx serves the console's files: compressed, kept only where that is safe, and never the page in place of
# a file that is gone. Needs frontend/dist (npm run build).
#
#   ENGINE=podman ./scripts/tests/web-files.sh        (default: docker)
set -euo pipefail

cd "$(dirname "$0")/../../frontend"
ENGINE=${ENGINE:-docker} BOX=fjord-web-test-$$
nginx=$(sed -n 's/^FROM \(nginx:[^ ]*\)$/\1/p' Dockerfile)
trap '"$ENGINE" rm -f "$BOX" >/dev/null' EXIT
"$ENGINE" run -d --rm --name "$BOX" --memory 128m --add-host fjord-api:127.0.0.1 -p 127.0.0.1::80 \
  -v "$PWD/dist:/usr/share/nginx/html:ro" -v "$PWD/nginx.conf:/etc/nginx/conf.d/default.conf:ro" \
  -v "$PWD/nginx-console.conf:/etc/nginx/fjord/console.conf:ro" "docker.io/library/$nginx" >/dev/null
at=http://$("$ENGINE" port "$BOX" 80/tcp | head -1)
curl -sS --retry 20 --retry-delay 1 --retry-all-errors -o /dev/null "$at/"

failed=0
check() { # name, path, what the status and headers must have in them...
  local name=$1 path=$2 got want
  shift 2
  got=$(curl -sS -D - -o /dev/null -H 'Accept-Encoding: gzip' "$at$path" | tr -d '\r')
  for want in "$@" 'X-Frame-Options: DENY' 'X-Content-Type-Options: nosniff' 'Referrer-Policy: same-origin'; do
    if [[ "$want" == !* ]] && grep -qi "${want#!}" <<<"$got" || [[ "$want" != !* ]] && ! grep -qi "$want" <<<"$got"; then
      printf 'FAIL  %s: %s\n%s\n' "$name" "$want" "$got"
      failed=1
    fi
  done
}
main=$(curl -sS "$at/" | grep -oE '/assets/index-[^"]+\.js')
style=$(curl -sS "$at/" | grep -oE '/assets/index-[^"]+\.css')
check "the main file" "$main" ' 200 ' 'Content-Encoding: gzip' 'Vary: Accept-Encoding' 'Cache-Control: max-age=31536000'
check "the styles" "$style" ' 200 ' 'Content-Encoding: gzip' 'Cache-Control: max-age=31536000'
check "the page" / ' 200 ' 'Cache-Control: no-cache' 'Content-Type: text/html'
check "a page's address" /projects/p/vms ' 200 ' 'Cache-Control: no-cache' 'Content-Type: text/html'
check "a file that is gone" /assets/index-gone.js ' 404 ' '!Cache-Control'
check "the API" /api/v1/health ' 502 ' '!Content-Encoding' '!Cache-Control' # there is none here
[ "$failed" = 0 ] && echo "all passed"
exit "$failed"
