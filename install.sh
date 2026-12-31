#!/bin/sh
# Builds paddock and installs its three programs into one directory:
#   ./install.sh                 ~/.cargo/bin, which rustup puts on your PATH
#   ./install.sh /usr/local/bin  somewhere else
set -eu
cd "$(dirname "$0")"
dir=${1:-${CARGO_HOME:-$HOME/.cargo}/bin}

cargo build --release --locked
target=${CARGO_TARGET_DIR:-target}/release
mkdir -p "$dir"
for program in core-server agent-ctl paddock; do
    # A new file, then a rename: overwriting a program that is running fails
    # on Linux and gets the next start killed on macOS.
    cp "$target/$program" "$dir/.$program.new"
    mv -f "$dir/.$program.new" "$dir/$program"
done
echo "installed core-server, agent-ctl and paddock in $dir"

case ":$PATH:" in
*":$dir:"*) echo "start it with: paddock <project directory>" ;;
*)
    echo "$dir is not on your PATH. Add this line to ~/.zshrc or ~/.bashrc and open a new terminal:"
    echo "  export PATH=\"$dir:\$PATH\""
    ;;
esac
if "$dir/agent-ctl" server status >/dev/null 2>&1; then
    echo "a daemon from before is still running. 'agent-ctl server stop --force' ends it and its panes;"
    echo "the next start brings your workspaces back."
fi
