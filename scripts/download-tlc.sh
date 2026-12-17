#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 1 ]]; then
  printf 'Usage: %s <output-jar>\n' "$0" >&2
  exit 2
fi

destination=$1
download=$(mktemp -- "${destination}.XXXXXX")
trap 'rm -f -- "$download"' EXIT

# The upstream v1.8.0 and rolling tags are updated in place by upstream CI.
curl --fail --location --show-error --silent --retry 3 \
  --output "$download" \
  https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar
printf '%s  %s\n' '936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88' "$download" | sha256sum --check -
mv -fT -- "$download" "$destination"
