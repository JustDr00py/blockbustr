#!/usr/bin/env bash
# Restores blockbustr's database from a backup.sh dump (deploy/README.md
# "Backups"). The database is dropped and created again before the dump is
# loaded, so tables from a newer blockbustr than the dump (a migration that
# ran after it was taken) can't survive and fail that migration on start.
# Redis is restarted (cached tokens and query results would outlive the
# restored data), and blockbustr is stopped meanwhile and started after.
#
#   deploy/restore.sh                                   # the newest dump in deploy/backups
#   deploy/restore.sh deploy/backups/blockbustr-20261130-033000.dump
#   BACKUP_DIR=/mnt/nas/blockbustr deploy/restore.sh    # the newest dump there
#   YES=1 deploy/restore.sh <dump>                      # don't ask
#   SKIP_BACKUP=1 deploy/restore.sh <dump>              # no safety dump first
#
# Before restoring it dumps the current database to pre-restore-<time>.dump
# in BACKUP_DIR, so a wrong restore can be undone (restore that file). The dump needs the same
# BLOCKBUSTR_SECRET_KEY it was taken under, or addon URLs and debrid keys
# have to be entered again. Runs everything inside the containers, so the
# host needs no Postgres client.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
BACKUP_DIR=${BACKUP_DIR:-$here/backups}
ENGINE=${ENGINE:-$(command -v podman >/dev/null && echo podman || echo docker)}
DB=blockbustr
DB_USER=blockbustr

# The compose containers by service: podman-compose names them
# blockbustr_<service>_1, docker compose deploy-<service>-1.
container() { # service, all (include stopped)
	"$ENGINE" ps ${2:+-a} --format '{{.Names}}' | grep -m1 -E "(^|[_-])$1([_-]1)?\$" || true
}

dump=${1:-$(ls -1t "$BACKUP_DIR"/blockbustr-*.dump 2>/dev/null | head -n1 || true)}
[ -n "$dump" ] || { echo "no dump given and none in $BACKUP_DIR" >&2; exit 1; }
[ -f "$dump" ] || { echo "no such file: $dump" >&2; exit 1; }

PG=${PG_CONTAINER:-$(container postgres)}
[ -n "$PG" ] || { echo "no running postgres container (start it, or set PG_CONTAINER)" >&2; exit 1; }
APP=${APP_CONTAINER:-$(container blockbustr all)}
REDIS=${REDIS_CONTAINER:-$(container redis all)}

# Check the dump reads before touching anything.
"$ENGINE" exec -i "$PG" pg_restore --list >/dev/null <"$dump" || { echo "$dump isn't a readable pg_dump custom-format file" >&2; exit 1; }

echo "Restore $dump ($(du -h "$dump" | cut -f1), $(date -r "$dump" '+%Y-%m-%d %H:%M'))"
echo "  into database '$DB' in $PG, replacing everything in it."
[ -n "$APP" ] && echo "  $APP is stopped meanwhile and started after."
if [ -z "${YES:-}" ]; then
	read -r -p "Continue? [y/N] " ok
	case $ok in y | Y | yes | YES) ;; *) echo "nothing changed"; exit 1 ;; esac
fi

if [ -z "${SKIP_BACKUP:-}" ]; then
	# Named apart from backup.sh's dumps: never picked as "the newest dump"
	# by a later restore, nor counted in backup.sh's KEEP.
	safety="$BACKUP_DIR/pre-restore-$(date +%Y%m%d-%H%M%S).dump"
	echo "Backing up the current database to $safety..."
	mkdir -p "$BACKUP_DIR"
	"$ENGINE" exec "$PG" pg_dump -U "$DB_USER" -d "$DB" --format=custom >"$safety.part"
	mv "$safety.part" "$safety"
fi

started=
if [ -n "$APP" ] && [ "$("$ENGINE" inspect -f '{{.State.Running}}' "$APP")" = true ]; then
	echo "Stopping $APP..."
	"$ENGINE" stop "$APP" >/dev/null
	started=1
fi
# Started again however the restore ends: a failed restore still leaves a
# database it can migrate (empty, or partly loaded), and errors say so.
trap '[ -n "$started" ] && { echo "Starting $APP..."; "$ENGINE" start "$APP" >/dev/null; }' EXIT

echo "Recreating database '$DB'..."
"$ENGINE" exec "$PG" psql -U "$DB_USER" -d postgres -v ON_ERROR_STOP=1 -q \
	-c "DROP DATABASE IF EXISTS $DB WITH (FORCE)" \
	-c "CREATE DATABASE $DB OWNER $DB_USER"

echo "Loading the dump..."
"$ENGINE" exec -i "$PG" pg_restore -U "$DB_USER" -d "$DB" --no-owner --exit-on-error <"$dump"

if [ -n "$REDIS" ]; then
	echo "Restarting $REDIS (drops caches from before the restore)..."
	"$ENGINE" restart "$REDIS" >/dev/null
fi

items=$("$ENGINE" exec "$PG" psql -U "$DB_USER" -d "$DB" -Atc 'SELECT count(*) FROM items' 2>/dev/null || echo "?")
echo "Restored: $items items. blockbustr runs any newer migrations on start."
