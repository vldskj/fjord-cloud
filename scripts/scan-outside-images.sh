#!/usr/bin/env bash
# Scans the images in .github/outside-images.txt one after the other, and fails when one has a critical vulnerability
# that can be fixed and is not in .github/outside-images.trivyignore.yaml, or cannot be scanned.
#
#   ./scripts/scan-outside-images.sh <trivy image>
set -uo pipefail
cd "$(dirname "$0")/.."

failed=0
while read -r image; do
  ./scripts/report-vulnerabilities.sh "$image" \
    docker run --rm -v fjord-trivy:/root/.cache -v "$PWD/.github:/lists:ro" "$1" \
    image --image-src remote --platform linux/amd64 --quiet --scanners vuln --severity CRITICAL --ignore-unfixed \
    --ignorefile /lists/outside-images.trivyignore.yaml --exit-code 1 "$image" < /dev/null || failed=1
done < <(grep -v -e '^#' -e '^$' .github/outside-images.txt)
exit "$failed"
