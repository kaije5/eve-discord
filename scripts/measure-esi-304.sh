#!/usr/bin/env bash
# Opt-in live measurement of ESI's conditional-request behaviour for one market's order book
# (ADR 0048, docs/integrations/eve-esi.md#measuring-304-behaviour-opt-in).
#
# Usage: ESI_USER_AGENT='my-app/1 (me@example.com)' ESI_COMPATIBILITY_DATE=YYYY-MM-DD bash scripts/measure-esi-304.sh <region_id> <type_id> [pages]
#
# It sends public, unauthenticated GETs only: one unconditional request per page, then one
# conditional request (If-None-Match) per page. It prints status and headers; it stores nothing and
# touches no database. Run it by hand from a workstation, not from CI and not from a deployment.
set -euo pipefail

region="${1:?region id}"
type_id="${2:?type id}"
pages="${3:-2}"
: "${ESI_USER_AGENT:?set ESI_USER_AGENT to an application name and a contact address}"
base="${ESI_BASE_URL:-https://esi.evetech.net}"
: "${ESI_COMPATIBILITY_DATE:?set ESI_COMPATIBILITY_DATE to the date your deployment sends (YYYY-MM-DD)}"
compat="$ESI_COMPATIBILITY_DATE"

case "$region$type_id$pages" in *[!0-9]*) echo "region, type and pages must be numbers" >&2; exit 2;; esac

request() { # page etag -> prints "status etag last-modified expires x-pages"
  local page="$1" etag="${2:-}" hdr
  local args=(-sS -o /dev/null -D - --max-time 30 -A "$ESI_USER_AGENT" -H "X-Compatibility-Date: $compat" -H 'Accept: application/json')
  [ -n "$etag" ] && args+=(-H "If-None-Match: $etag")
  hdr=$(curl "${args[@]}" "$base/markets/$region/orders?type_id=$type_id&order_type=all&page=$page")
  awk -v IGNORECASE=1 'BEGIN{s="-";e="-";l="-";x="-";p="-"}
    /^HTTP/{s=$2} /^etag:/{e=$2} /^last-modified:/{sub(/^[^:]*: */,"");sub(/\r$/,"");l=$0}
    /^expires:/{sub(/^[^:]*: */,"");sub(/\r$/,"");x=$0} /^x-pages:/{sub(/\r$/,"");p=$2}
    END{printf "%s|%s|%s|%s|%s\n", s, e, l, x, p}' <<<"$hdr"
}

declare -a etags
for ((p = 1; p <= pages; p++)); do
  IFS='|' read -r status etag lm exp xp <<<"$(request "$p")"
  etags[p]="$etag"
  echo "page $p unconditional: status=$status etag=$etag last-modified=$lm expires=$exp x-pages=$xp"
  sleep 1
done
for ((p = 1; p <= pages; p++)); do
  IFS='|' read -r status etag lm exp xp <<<"$(request "$p" "${etags[p]}")"
  echo "page $p conditional:   status=$status etag=$etag last-modified=$lm expires=$exp x-pages=$xp"
  sleep 1
done
