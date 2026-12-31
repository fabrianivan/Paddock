#!/usr/bin/env bash
# Copies alchemica (the committed code) to a server, without needing a git host:
#
#   deploy/ship.sh you@alchemica.your-group.com [/opt/alchemica]
#
# Then on the server: cd /opt/alchemica/deploy && ./setup.sh
#
# The server's own settings (deploy/.env, deploy/alchemica.toml, deploy/integrations.env) are
# copied only if the server doesn't have them yet: setup.sh writes the keys that encrypt people's
# tokens into deploy/.env there, and overwriting them would lock everyone out.
set -euo pipefail

host="${1:?usage: deploy/ship.sh user@server [folder]}"
dir="${2:-/opt/alchemica}"
cd "$(dirname "$0")/.."

git diff --quiet HEAD -- || echo "Note: uncommitted changes aren't shipped (it sends the last commit, $(git rev-parse --short HEAD))."
echo "Sending $(git rev-parse --short HEAD) to $host:$dir …"
git archive --format=tar HEAD | ssh "$host" "mkdir -p '$dir' && tar -x -C '$dir'"

for f in deploy/.env deploy/alchemica.toml deploy/integrations.env; do
  [ -f "$f" ] || continue
  if ssh "$host" "test -e '$dir/$f'"; then
    echo "  $f: the server has its own; left alone"
  else
    scp -q "$f" "$host:$dir/$f" && ssh "$host" "chmod 600 '$dir/$f'" && echo "  $f: copied"
  fi
done
echo "Shipped. Next, on the server:  cd $dir/deploy && ./setup.sh"
