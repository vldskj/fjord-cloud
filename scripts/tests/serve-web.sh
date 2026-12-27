#!/usr/bin/env bash
# Serves frontend/dist (npm run build) as the web image does: with its nginx, its version and its settings, but without
# an API. Whatever the Content-Security-Policy stops is written to the container's log, as "csp-report {...}".
#
#   ENGINE=podman ./scripts/tests/serve-web.sh <container name> [port]        (default: docker, any free port)
set -euo pipefail

cd "$(dirname "$0")/../../frontend"
nginx=$(sed -n 's/^FROM \(nginx:[^ ]*\)$/\1/p' Dockerfile)
exec "${ENGINE:-docker}" run -d --rm --name "$1" --memory 128m --add-host fjord-api:127.0.0.1 -p "127.0.0.1:${2:-}:80" \
  -v "$PWD/dist:/usr/share/nginx/html:ro" -v "$PWD/nginx.conf:/etc/nginx/conf.d/default.conf:ro" \
  -v "$PWD/nginx-console.conf:/console.conf:ro" --entrypoint sh "docker.io/library/$nginx" -ec '
    mkdir -p /etc/nginx/fjord
    sed "/^add_header Content-Security-Policy /s|\" always;|; report-uri /csp-report\" always;|" /console.conf >/etc/nginx/fjord/console.conf
    grep -q "report-uri /csp-report" /etc/nginx/fjord/console.conf
    cat >>/etc/nginx/fjord/console.conf <<"CONF"
location = /csp-report {
    access_log /dev/stdout csp;
    client_body_in_single_buffer on;
    proxy_pass http://127.0.0.1:81/; # nginx reads the report only to pass it on
}
CONF
    cat >/etc/nginx/conf.d/00-report.conf <<"CONF"
log_format csp escape=none "csp-report $request_body";
server {
    listen 127.0.0.1:81;
    access_log off;
    return 204;
}
CONF
    exec nginx -g "daemon off;"'
