#!/usr/bin/env bash
# Compares a running eve-image-server with images.evetech.net.
#
# For every path it checks three answers:
#   upstream            the reference
#   local, native fmt   ?format=png or jpeg, whatever upstream sends: same
#                       status, Content-Type and dimensions (same body for
#                       errors and JSON lists)
#   local, default      no format, so WebP: same status and dimensions
#
# Usage: scripts/compare.sh [path...]
#   LOCAL=http://localhost:8080 UPSTREAM=https://images.evetech.net
set -uo pipefail

LOCAL=${LOCAL:-http://localhost:8080}
UPSTREAM=${UPSTREAM:-https://images.evetech.net}

paths=("$@")
if [ ${#paths[@]} -eq 0 ]; then
  paths=(
    /types/34/icon
    "/types/34/icon?size=32"
    "/types/34/icon?size=128"
    "/types/34/icon?size=1024"
    /types/22456/render
    "/types/22456/render?size=64"
    "/types/22456/render?size=1024"
    /types/22456/icon
    /types/11568/bp
    /types/11568/bpc
    "/types/30752/relic?size=128"
    /types/16868/reaction
    /types/16868
    /types/34
    /types/22456
    /types/11568
    /types/603/icon
    /types/603
    "/types/34/render"
    "/types/34/icon?size=48"
    "/types/34/icon?tenant=foo"
    /types/999999999/icon
    /types/abc/icon
    /foo/34
    /corporations/500001/logo
    "/corporations/1000125/logo?size=64"
    /corporations/1/logo
    /alliances/1/logo
    "/alliances/99011477/logo?size=64"
    "/characters/91072482/portrait?size=128"
    "/characters/1/portrait?size=64"
  )
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# fetch URL NAME: writes NAME.body and prints "status|content-type"
fetch() {
  curl -s -o "$tmp/$2.body" -w '%{http_code}|%{content_type}' "$1"
}

dims() {
  [ -s "$1" ] || { echo "-"; return; }
  local d
  d=$(file -b "$1" | grep -oE '[0-9]+ ?x ?[0-9]+' | tail -1 | tr -d ' ')
  if [ -z "$d" ] && [ "$(head -c 4 "$1")" = RIFF ]; then
    # file does not print the size of lossless or extended WebP: read the
    # header. b[0..3] is the chunk name at offset 12.
    local -a b
    read -r -a b < <(od -An -tu1 -v -j12 -N18 "$1")
    case "$(dd if="$1" bs=1 skip=12 count=4 2>/dev/null)" in
      VP8L) d="$((1 + (b[9] | (b[10] & 0x3f) << 8)))x$((1 + ((b[10] >> 6) | b[11] << 2 | (b[12] & 0x0f) << 10)))" ;;
      VP8X) d="$((1 + (b[12] | b[13] << 8 | b[14] << 16)))x$((1 + (b[15] | b[16] << 8 | b[17] << 16)))" ;;
    esac
  fi
  echo "${d:--}"
}

with_format() {
  case "$1" in
    *\?*) echo "$1&format=$2" ;;
    *) echo "$1?format=$2" ;;
  esac
}

fail=0
printf '%-44s %-30s %-30s %-24s %s\n' PATH UPSTREAM LOCAL-NATIVE LOCAL-DEFAULT RESULT
for p in "${paths[@]}"; do
  IFS='|' read -r ust uct < <(fetch "$UPSTREAM$p" up)
  udim=$(dims "$tmp/up.body")
  native=""
  case "$uct" in
    image/png) native=png ;;
    image/jpeg) native=jpeg ;;
  esac

  if [ -n "$native" ]; then
    IFS='|' read -r nst nct < <(fetch "$LOCAL$(with_format "$p" "$native")" native)
  else
    IFS='|' read -r nst nct < <(fetch "$LOCAL$p" native)
  fi
  ndim=$(dims "$tmp/native.body")
  IFS='|' read -r dst dct < <(fetch "$LOCAL$p" def)
  ddim=$(dims "$tmp/def.body")

  ok=1
  [ "$nst" = "$ust" ] && [ "$nct" = "$uct" ] || ok=0
  if [ -n "$native" ]; then
    [ "$ndim" = "$udim" ] || ok=0
    [ "$dst" = "$ust" ] && [ "$dct" = "image/webp" ] && [ "$ddim" = "$udim" ] || ok=0
  else
    # Errors and JSON lists: the body must match byte for byte.
    cmp -s "$tmp/up.body" "$tmp/native.body" || ok=0
    [ "$dst" = "$ust" ] || ok=0
  fi

  result=OK
  if [ $ok -eq 0 ]; then
    result=FAIL
    fail=1
  fi
  printf '%-44s %-30s %-30s %-24s %s\n' "$p" "$ust ${uct%%;*} $udim" "$nst ${nct%%;*} $ndim" "$dst ${dct%%;*} $ddim" "$result"
done
exit $fail
