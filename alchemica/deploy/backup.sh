#!/bin/sh
# Runs inside the "backup" service (the postgres image): a pg_dump every BACKUP_EVERY_HOURS into
# /backups (= $ALCHEMICA_DATA/backups on the host), keeping BACKUP_KEEP_DAYS of them.
#
#   docker compose run --rm backup once     # one backup now, e.g. before an upgrade
#
# Copy $ALCHEMICA_DATA/backups somewhere else too (another machine, object storage): a backup on
# the same disk doesn't survive losing that disk.
set -eu
every=${BACKUP_EVERY_HOURS:-24}
keep=${BACKUP_KEEP_DAYS:-14}
mkdir -p /backups

backup() {
  stamp=$(date -u +%Y%m%d-%H%M%S)
  file="/backups/alchemica-${stamp}.dump"
  if pg_dump --format=custom --no-owner --file="${file}.part"; then
    mv "${file}.part" "${file}"
    echo "backup: ${file} ($(du -h "${file}" | cut -f1))"
  else
    rm -f "${file}.part"
    echo "backup FAILED at ${stamp}" >&2
    return 1
  fi
}

if [ "${1:-}" = "once" ]; then
  backup
  exit $?
fi

echo "backups: every ${every}h into /backups, kept ${keep} days"
while true; do
  backup || true
  find /backups -name 'alchemica-*.dump' -mtime +"${keep}" -delete
  sleep $((every * 3600))
done
