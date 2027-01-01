#!/usr/bin/env bash
# Opt-in live measurement of ESI's conditional-request behaviour for one market's order book
# (ADR 0048 and its amendment, docs/integrations/eve-esi.md#measuring-304-behaviour-opt-in).
#
# Usage: ESI_USER_AGENT='my-app/1 (me@example.com)' ESI_COMPATIBILITY_DATE=YYYY-MM-DD bash scripts/measure-esi-304.sh <region_id> <type_id> [max_pages]
#
# It sends public, unauthenticated GETs only: page 1 unconditionally to learn X-Pages, every other
# page unconditionally (at most max_pages, default 50), then one conditional request (If-None-Match)
# per page. It prints status and headers of each request and a verdict on whether the whole market
# would be confirmed. It stores nothing and touches no database. Run it by hand from a workstation,
# not from CI and not from a deployment. It is for multi-page markets: pick one (for example
# Tritanium, 34, in The Forge, 10000002) and repeat it over some minutes across an Expires boundary.
set -euo pipefail

region="${1:?region id}"
type_id="${2:?type id}"
max_pages="${3:-50}"
: "${ESI_USER_AGENT:?set ESI_USER_AGENT to an application name and a contact address}"
base="${ESI_BASE_URL:-https://esi.evetech.net}"
: "${ESI_COMPATIBILITY_DATE:?set ESI_COMPATIBILITY_DATE to the date your deployment sends (YYYY-MM-DD)}"
compat="$ESI_COMPATIBILITY_DATE"

case "$region$type_id$max_pages" in *[!0-9]*) echo "region, type and max_pages must be numbers" >&2; exit 2;; esac

request() { # page etag -> prints "status|etag|last-modified|expires|x-pages"
  local page="$1" etag="${2:-}" hdr
  local args=(-sS -o /dev/null -D - --max-time 30 -A "$ESI_USER_AGENT" -H "X-Compatibility-Date: $compat" -H 'Accept: application/json')
  [ -n "$etag" ] && args+=(-H "If-None-Match: $etag")
  hdr=$(curl "${args[@]}" "$base/markets/$region/orders?type_id=$type_id&order_type=all&page=$page")
  # Header names are matched case-insensitively (HTTP/2 sends them in lower case); plain awk only.
  awk 'BEGIN{s="-";e="-";l="-";x="-";p="-"}
    { n = tolower($1); v = $0; sub(/^[^:]*: */, "", v); sub(/\r$/, "", v) }
    /^HTTP/ { s = $2 }
    n == "etag:" { e = v } n == "last-modified:" { l = v } n == "expires:" { x = v } n == "x-pages:" { p = v }
    END{printf "%s|%s|%s|%s|%s\n", s, e, l, x, p}' <<<"$hdr"
}

declare -a etags
IFS='|' read -r status etag lm exp xp <<<"$(request 1)"
[ "$status" = 200 ] || { echo "page 1 answered $status, not 200: stop" >&2; exit 1; }
pages=1
case "$xp" in ''|-|*[!0-9]*) ;; *) pages="$xp";; esac
[ "$pages" -le "$max_pages" ] || { echo "the market has $pages pages, more than max_pages $max_pages: stop" >&2; exit 1; }
etags[1]="$etag"
echo "page 1 unconditional: status=$status etag=$etag last-modified=$lm expires=$exp x-pages=$xp (pages=$pages)"
first_lm="$lm"
for ((p = 2; p <= pages; p++)); do
  sleep 1
  IFS='|' read -r status etag lm exp xp <<<"$(request "$p")"
  etags[p]="$etag"
  echo "page $p unconditional: status=$status etag=$etag last-modified=$lm expires=$exp x-pages=$xp"
  [ "$lm" = "$first_lm" ] || echo "  note: Last-Modified differs from page 1 (the collector treats that as an inconsistent read)"
done

all304=1; xpages_on_304=1; changed=0
for ((p = 1; p <= pages; p++)); do
  sleep 1
  IFS='|' read -r status etag lm exp xp <<<"$(request "$p" "${etags[p]}")"
  echo "page $p conditional:   status=$status etag=$etag last-modified=$lm expires=$exp x-pages=$xp"
  if [ "$status" = 304 ]; then
    [ "$xp" = "$pages" ] || xpages_on_304=0
  else
    all304=0; changed=1
  fi
done

if [ "$changed" = 1 ]; then
  echo "verdict: CHANGED (a page did not answer 304: the market moved between the two passes; run it again a minute later)"
elif [ "$xpages_on_304" = 1 ]; then
  echo "verdict: ALL-304 with X-Pages ($pages pages): the collector would confirm this market"
else
  echo "verdict: ALL-304 but X-Pages missing or different on a 304: the collector cannot prove the page count and would read the market in full (ADR 0048 amendment, reconsider-when)"
fi
