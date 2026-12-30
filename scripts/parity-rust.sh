#!/usr/bin/env bash
# Builds the Rust parity server (G06.1): the pinned L02 reference with the clock seam, as a test
# executable. Prints the executable's path on the last line of stdout; point PARITY_RUST_SERVER at
# it and run the Go parity tests (see docs/development/testing.md).
#
#   PARITY_RUST_REF   git ref of the reference (default v0.1.0-rc.6, the L02 release candidate)
#   PARITY_RUST_DIR   work directory (default ~/.cache/eve-companion-parity); holds the source
#                     extract and the cargo target directory, so repeat builds are incremental
#
# The source is read with `git archive`, so the working tree is never touched. The seam
# (contracts/parity/rust/clock-seam.patch) adds two test hooks that do nothing unless set: a clock
# override and an SSO base URL. It changes no behavior of the reference.
set -euo pipefail
cd "$(dirname "$0")/.."
ref="${PARITY_RUST_REF:-v0.1.0-rc.6}"
work="${PARITY_RUST_DIR:-$HOME/.cache/eve-companion-parity}"
git rev-parse --verify --quiet "$ref^{commit}" >/dev/null || { echo "ref $ref is not available (fetch tags)" >&2; exit 1; }
sha="$(git rev-parse "$ref^{commit}")"
src="$work/src-$sha"
if [ ! -d "$src" ]; then
  mkdir -p "$src"
  git archive "$sha" | tar -x -C "$src"
  patch -p1 -d "$src" < contracts/parity/rust/clock-seam.patch >&2
fi
cp contracts/parity/rust/parity_server.rs "$src/apps/companion/tests/parity_server.rs"
export SQLX_OFFLINE=true CARGO_TARGET_DIR="$work/target"
# No debug information and no incremental data: the target directory is a build cache, kept small.
export CARGO_PROFILE_DEV_DEBUG=0 CARGO_PROFILE_TEST_DEBUG=0 CARGO_INCREMENTAL=0
# The extract carries the reference's rust-toolchain.toml; make sure that toolchain is installed.
if command -v rustup >/dev/null; then (cd "$src" && rustup toolchain install --no-self-update >&2); fi
(cd "$src" && cargo test --locked -p companion --test parity_server --no-run --message-format=json 2>"$work/build.log" \
  | python3 -c '
import json, sys
exe = None
for line in sys.stdin:
    try:
        m = json.loads(line)
    except ValueError:
        continue
    if m.get("reason") == "compiler-artifact" and m.get("executable") and m["target"]["name"] == "parity_server":
        exe = m["executable"]
if not exe:
    sys.exit("no parity_server executable in the cargo output")
print(exe)') || { tail -40 "$work/build.log" >&2; exit 1; }
