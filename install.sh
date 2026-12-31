#!/bin/sh
# Installs Paddock:
#   ./install.sh                  everything, commands in ~/.cargo/bin (rustup puts it on your PATH)
#   ./install.sh /usr/local/bin   the commands somewhere else
#   ./install.sh --terminal       only the terminal side (needs nothing but Rust)
# Run it again to update.
set -eu
cd "$(dirname "$0")"
jobs=yes
bin=
for arg in "$@"; do
    case "$arg" in
    --terminal) jobs=no ;;
    -*) sed -n '2,6s/^# //p' "$0"; exit 2 ;;
    *) bin=$arg ;;
    esac
done
bin=${bin:-${CARGO_HOME:-$HOME/.cargo}/bin}

missing() {
    echo "$1" >&2
    exit 1
}
command -v cargo >/dev/null 2>&1 || missing "Rust is missing. Get it from https://rustup.rs, then run this again."

if [ "$jobs" = yes ]; then
    # Say what is missing before the long build, not after it.
    python=
    for candidate in python3 python3.14 python3.13 python3.12 python3.11; do
        if "$candidate" -c 'import sys, venv, ensurepip; sys.exit(sys.version_info < (3, 11))' >/dev/null 2>&1; then
            python=$candidate
            break
        fi
    done
    [ -n "$python" ] || missing "Jobs need Python 3.11 or later (with venv). Install it, or run ./install.sh --terminal for the terminal side only."
    node -e 'process.exit(parseInt(process.versions.node) < 20 ? 1 : 0)' >/dev/null 2>&1 && command -v npm >/dev/null 2>&1 ||
        missing "The dashboard needs Node 20 or later. Install it, or run ./install.sh --terminal for the terminal side only."
fi

./terminal/install.sh "$bin"

if [ "$jobs" = yes ]; then
    echo "building the dashboard"
    npm --prefix web ci --no-audit --no-fund
    npm --prefix web run build
    home=${ALCHEMICA_HOME:-$HOME/.alchemica}
    mkdir -p "$home"
    [ -x "$home/venv/bin/python" ] || "$python" -m venv "$home/venv"
    "$home/venv/bin/python" -m pip install --quiet --upgrade .
    ln -sf "$home/venv/bin/alchemica" "$bin/alchemica"
    echo
    echo "Paddock is installed. Next, in the folder where its settings should live:"
    echo "  paddock setup     connects Jira, GitHub and Claude"
    echo "  paddock serve     starts the dashboard and runs jobs"
    echo "  paddock           opens the terminal, where each job has its workspace"
fi
