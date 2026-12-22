#!/usr/bin/env bash
# Sluice: install a release from a tar.gz on stdin, restart, health-check, roll back on failure.
# Installed at /opt/sluice/bin/release and run only via the CI key's forced command:
#   tar czf - RELEASE sluice | ssh sluicedeploy@vm
# It runs as root, but never executes the uploaded binary as root: the version
# probe and the service both run as the unprivileged `sluice` user.
set -euo pipefail
ROOT=/opt/sluice
APP=$ROOT/app
PREV=$ROOT/app.prev
MAX_TGZ=$((100 * 1024 * 1024))   # compressed upload cap
MAX_FILE_KB=$((300 * 1024))      # per extracted file cap (ulimit -f, KiB)
DATA=/var/lib/sluice
DB=$DATA/sluice.sqlite
BACKUPS=/var/backups/sluice
PRE_TMP=$DATA/predeploy.tmp
NEW=$(mktemp -d $ROOT/app.new.XXXX)
TGZ=$(mktemp $ROOT/release.XXXX.tgz)
trap 'rm -rf "$NEW" "$TGZ" "$PRE_TMP"' EXIT
PORT=$(sed -n 's/^SLUICE_PORT=//p' /etc/sluice/env); PORT=${PORT:-8787}

healthy() {
  for _ in $(seq 1 20); do
    curl -fsS -m 3 "http://127.0.0.1:$PORT/health" >/dev/null 2>&1 && return 0
    sleep 1
  done
  return 1
}

# The database's schema version (PRAGMA user_version), read as the sluice user so any
# -wal/-shm file SQLite creates keeps the right owner. Prints "none" without a database.
db_version() {
  [ -f "$DB" ] || { echo none; return 0; }
  if command -v sqlite3 >/dev/null 2>&1; then
    runuser -u sluice -- sqlite3 -readonly "$DB" 'PRAGMA user_version;'
  else
    runuser -u sluice -- python3 -I -c 'import sqlite3,sys; print(sqlite3.connect("file:"+sys.argv[1]+"?mode=ro",uri=True).execute("PRAGMA user_version").fetchone()[0])' "$DB"
  fi
}

head -c $((MAX_TGZ + 1)) > "$TGZ"
[ "$(stat -c %s "$TGZ")" -le "$MAX_TGZ" ] || { echo "release tarball exceeds $MAX_TGZ bytes"; exit 1; }
# Exactly RELEASE + sluice. Links, traversal, duplicates and any other file
# are rejected before extraction.
python3 "$ROOT/bin/validate_release.py" "$TGZ"
( ulimit -f "$MAX_FILE_KB"; tar xzf "$TGZ" -C "$NEW" --no-same-owner --no-same-permissions --no-overwrite-dir )
for f in RELEASE sluice; do
  { [ -f "$NEW/$f" ] && [ ! -L "$NEW/$f" ] && [ "$(stat -c %h "$NEW/$f")" = 1 ]; } || { echo "release $f is not a plain file"; exit 1; }
done
chown -R root:root "$NEW"; chmod -R a+rX "$NEW"; chmod 0755 "$NEW" "$NEW/sluice"; chmod 0644 "$NEW/RELEASE"
ver=$(runuser -u sluice -- env -i timeout 10 "$NEW/sluice" version) || { echo "sluice binary does not run on this host"; exit 1; }
echo "release binary: $ver"

# Pre-deploy backup with the CURRENT binary (it understands the current schema), so a
# rollback can undo a schema upgrade the new binary made. Same pattern as sluice-backup.
rel=$(head -c 64 "$NEW/RELEASE" | tr -cd 'A-Za-z0-9._-'); rel=${rel:-unknown}
predeploy=""
schema_before=$(db_version) || schema_before=unknown
if [ -x "$APP/sluice" ] && [ -f "$DB" ]; then
  install -d -m 0700 -o root -g root "$BACKUPS"
  predeploy="$BACKUPS/predeploy-$rel.sqlite"
  rm -f "$PRE_TMP"
  systemd-run --quiet --wait --collect --pipe -p User=sluice -p Group=sluice \
    -p EnvironmentFile=/etc/sluice/env -p Environment=SLUICE_DATA_DIR=$DATA "$APP/sluice" backup "$PRE_TMP" \
    || { echo "pre-deploy backup failed; not deploying"; exit 1; }
  mv "$PRE_TMP" "$predeploy"; chown root:root "$predeploy"; chmod 0600 "$predeploy"
  echo "pre-deploy backup: $predeploy (schema version $schema_before)"
  # Keep the 3 newest.
  find "$BACKUPS" -maxdepth 1 -name 'predeploy-*.sqlite' -printf '%T@ %p\n' | sort -rn | tail -n +4 | cut -d' ' -f2- | xargs -r rm -f --
fi

# Swap directories; the previous release stays in app.prev for rollback.
rm -rf "$PREV"
[ -d "$APP" ] && mv "$APP" "$PREV"
mv "$NEW" "$APP"
started=1
systemctl restart sluice || started=0
if [ "$started" -eq 1 ] && healthy; then
  echo "deployed $(cat "$APP/RELEASE" 2>/dev/null || echo unknown); sluice healthy"
  exit 0
fi

echo "sluice unhealthy after deploy; rolling back"
journalctl -u sluice -n 30 --no-pager || true
[ -d "$PREV" ] || { echo "no previous release to roll back to"; exit 1; }
systemctl stop sluice || true
# The old binary refuses a database whose schema the new one upgraded: put back the
# pre-deploy copy. Writes made since the deploy started are lost.
schema_after=$(db_version) || schema_after=unknown
if [ "$schema_after" != "$schema_before" ]; then
  if [ -n "$predeploy" ] && [ -f "$predeploy" ]; then
    echo "schema version changed ($schema_before -> $schema_after); restoring $predeploy"
    rm -f "$DB-wal" "$DB-shm"
    install -m 0600 -o sluice -g sluice "$predeploy" "$DB.restore"
    mv -f "$DB.restore" "$DB"
  else
    echo "schema version changed ($schema_before -> $schema_after) but there is no pre-deploy backup"
  fi
fi
rm -rf "$ROOT/app.failed"; mv "$APP" "$ROOT/app.failed"; mv "$PREV" "$APP"
systemctl start sluice
if healthy; then echo "rolled back to $(cat "$APP/RELEASE" 2>/dev/null || echo previous release)"; else echo "rollback also unhealthy"; fi
exit 1
