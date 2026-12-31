#!/bin/sh
# Set up (or update) alchemica on this Docker host. Safe to run again at any time:
#   1. checks deploy/.env and deploy/alchemica.toml exist
#   2. builds the alchemica image and the job image
#   3. fills in generated secrets in .env (never replaces one that is already set)
#   4. finds the Docker socket's group, creates the data folders
#   5. checks the configuration, starts everything, and runs `alchemica doctor`
set -eu
cd "$(dirname "$0")"

say()  { printf '\033[1;35m⚗ %s\033[0m\n' "$*"; }
fail() { printf '\033[1;31m✗ %s\033[0m\n' "$*" >&2; exit 1; }
build() {  # a build downloads a lot; one network hiccup shouldn't end the setup
  docker build -q "$@" >/dev/null || { say "That build failed. Trying once more…"; docker build -q "$@" >/dev/null; }
}

docker compose version >/dev/null 2>&1 || fail "This needs Docker with Compose v2 (the \`docker compose\` command)."

if [ ! -f .env ]; then
  cp .env.example .env
  chmod 600 .env
  fail "Created deploy/.env from the example. Fill it in, then run ./setup.sh again."
fi
if [ ! -f alchemica.toml ]; then
  cp alchemica.example.toml alchemica.toml
  fail "Created deploy/alchemica.toml from the example. Set your admins, email domains and companies, then run ./setup.sh again."
fi
chmod 600 .env
if [ ! -f integrations.env ]; then
  cp integrations.env.example integrations.env  # all commented out: chat and webhooks are optional
  say "Created deploy/integrations.env (chat channels and webhook secrets; optional)."
fi
chmod 600 integrations.env

get() { sed -n "s/^$1=//p" .env | tail -n 1; }
set_var() {  # NAME=value in .env: replaced if present, added if not
  tmp=$(mktemp)
  awk -v k="$1" -v v="$2" 'BEGIN { done = 0 } index($0, k "=") == 1 { print k "=" v; done = 1; next } { print } END { if (!done) print k "=" v }' .env > "$tmp"
  cat "$tmp" > .env
  rm -f "$tmp"
}

domain=$(get ALCHEMICA_DOMAIN)
data=$(get ALCHEMICA_DATA)
[ -n "$domain" ] || fail "Set ALCHEMICA_DOMAIN in deploy/.env."
case "$data" in
  /*) ;;
  *) fail "Set ALCHEMICA_DATA in deploy/.env to an absolute path, e.g. /srv/alchemica." ;;
esac
[ -n "$(get ANTHROPIC_API_KEY)" ] || fail "Set the group's ANTHROPIC_API_KEY in deploy/.env."

image=$(get ALCHEMICA_IMAGE)
image=${image:-alchemica:local}
say "Building the alchemica image ($image). The first build takes a few minutes…"
build -f Dockerfile -t "$image" ..
run() { docker run --rm "$image" "$@"; }

if [ -z "$(get POSTGRES_PASSWORD)" ]; then
  set_var POSTGRES_PASSWORD "$(run python -c 'import secrets; print(secrets.token_urlsafe(24))')"
  say "Generated POSTGRES_PASSWORD."
fi
if [ -z "$(get ALCHEMICA_SECRET_KEY)" ] || [ -z "$(get ALCHEMICA_ENCRYPTION_KEY)" ]; then
  keys=$(run alchemica keygen 2>/dev/null)
  [ -n "$(get ALCHEMICA_SECRET_KEY)" ] || set_var ALCHEMICA_SECRET_KEY "$(printf '%s\n' "$keys" | sed -n 's/^ALCHEMICA_SECRET_KEY=//p')"
  [ -n "$(get ALCHEMICA_ENCRYPTION_KEY)" ] || set_var ALCHEMICA_ENCRYPTION_KEY "$(printf '%s\n' "$keys" | sed -n 's/^ALCHEMICA_ENCRYPTION_KEY=//p')"
  say "Generated ALCHEMICA_SECRET_KEY and ALCHEMICA_ENCRYPTION_KEY. Back up deploy/.env now: without it, stored accounts can't be decrypted."
fi
if [ -z "$(get ALCHEMICA_VAPID_PRIVATE_KEY)" ]; then
  set_var ALCHEMICA_VAPID_PRIVATE_KEY "$(run alchemica keygen 2>/dev/null | sed -n 's/^ALCHEMICA_VAPID_PRIVATE_KEY=\([^ ]*\).*/\1/p')"
  say "Generated ALCHEMICA_VAPID_PRIVATE_KEY (push notifications)."
fi

set_var DOCKER_GID "$(docker run --rm -v /var/run/docker.sock:/var/run/docker.sock "$image" stat -c %g /var/run/docker.sock)"

say "Data folders in $data…"
docker run --rm --user 0 -v "$data:/d" "$image" \
  sh -c 'mkdir -p /d/home /d/backups && chown 10001:10001 /d/home && chmod 700 /d/home /d/backups'

runner=$(docker run --rm -v "$PWD/alchemica.toml:/c.toml:ro" -e ALCHEMICA_CONFIG=/c.toml "$image" \
  python -c 'from alchemica.config import load_settings; print(load_settings().sandbox.image)')
say "Building the job image ($runner)…"
build -f runner.Dockerfile -t "$runner" ..

say "Checking the configuration…"
docker compose run --rm --no-deps -T web alchemica doctor --role web --quick \
  || fail "Fix the items marked ✗ (in deploy/.env or deploy/alchemica.toml), then run ./setup.sh again."

say "Starting alchemica…"
docker compose up -d --wait
docker compose exec -T worker alchemica doctor --role worker || true

public=$(get ALCHEMICA_PUBLIC_URL)
say "Done: ${public:-https://$domain}"
echo "  Logs:    docker compose logs -f web worker"
echo "  Backups: $data/backups (nightly). Copy them off this machine too."
echo "  Next:    ROLLOUT.md, for each company."
