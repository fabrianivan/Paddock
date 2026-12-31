#!/bin/sh
# Put a backup back: replaces everything in alchemica's database with the backup's contents.
#
#   ./restore.sh /srv/alchemica/backups/alchemica-20261115-030000.dump
#
# People's connected accounts are encrypted with ALCHEMICA_ENCRYPTION_KEY: restore with the
# .env that was in use when the backup was taken, or everyone has to reconnect their accounts.
set -eu
cd "$(dirname "$0")"
file=${1:?usage: ./restore.sh <backup file>}
[ -f "$file" ] || { echo "No such file: $file" >&2; exit 1; }

if [ "${RESTORE_YES:-}" != "1" ]; then
  echo "This replaces everything in alchemica's database with:"
  echo "  $file"
  printf 'Type "restore" to continue: '
  read -r answer
  [ "$answer" = "restore" ] || { echo "Nothing changed."; exit 1; }
fi

echo "Stopping the services that use the database…"
docker compose stop web worker llm-proxy
docker compose cp "$file" db:/tmp/restore.dump
docker compose exec -T db pg_restore --clean --if-exists --no-owner -U alchemica -d alchemica /tmp/restore.dump
docker compose exec -T db rm -f /tmp/restore.dump
docker compose start llm-proxy worker web
echo "Restored from $file."
