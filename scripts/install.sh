#!/bin/sh
# Rune server installer, the script behind
#
#   curl -fsSL https://install.runestack.io | sudo sh
#
# It runs install-server.sh, which does the work and documents the flags; pass
# them after `-s --`. It exists because that script needs bash, and `| sudo sh`
# is dash on Debian and Ubuntu.
set -eu

URL="https://raw.githubusercontent.com/runestack/rune/released/scripts/install-server.sh"

# In a function so that a download cut off halfway runs nothing.
main() {
  command -v bash >/dev/null 2>&1 || { echo "[install] ERROR: bash is required" >&2; exit 1; }
  script=$(mktemp)
  curl -fsSL -o "$script" "$URL" || { echo "[install] ERROR: could not download $URL" >&2; rm -f "$script"; exit 1; }
  rc=0
  # stdin is the pipe this script arrived on; nothing below may read from it.
  bash "$script" "$@" </dev/null || rc=$?
  rm -f "$script"
  exit "$rc"
}

main "$@"
