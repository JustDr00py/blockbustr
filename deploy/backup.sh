#!/usr/bin/env bash
# Backs up blockbustr's database (TASKS P4.6, deploy/README.md "Backups").
# Postgres holds everything that matters; Redis and the cache directory are
# rebuilt from it (DESIGN §5). Writes a pg_dump custom-format file and keeps
# the newest KEEP of them.
#
#   deploy/backup.sh                         # → deploy/backups/blockbustr-<time>.dump
#   BACKUP_DIR=/mnt/nas/blockbustr KEEP=30 deploy/backup.sh
#
# Runs pg_dump inside the Postgres container, so the host needs no client.
#
# Offsite copy to Backblaze B2: set B2_BUCKET, B2_ACCOUNT_ID and
# B2_APPLICATION_KEY (in the environment or deploy/.env) and each new dump is
# uploaded to b2:<B2_BUCKET>/<B2_PATH>/ by a throwaway rclone container, so the
# host needs nothing installed and no root (RCLONE=host uses the host's rclone
# instead). Remote dumps older than
# B2_KEEP_DAYS (default 7; 0 keeps all) are deleted. A failed upload fails
# the script (so a timer shows it), but the local dump is kept.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
BACKUP_DIR=${BACKUP_DIR:-$here/backups}
KEEP=${KEEP:-7}
ENGINE=${ENGINE:-$(command -v podman >/dev/null && echo podman || echo docker)}
# podman-compose names it blockbustr_postgres_1, docker compose deploy-postgres-1.
PG_CONTAINER=${PG_CONTAINER:-$("$ENGINE" ps --format '{{.Names}}' | grep -m1 -E '(^|[_-])postgres([_-]1)?$' || true)}
[ -n "$PG_CONTAINER" ] || { echo "no running postgres container (set PG_CONTAINER)" >&2; exit 1; }

mkdir -p "$BACKUP_DIR"
out="$BACKUP_DIR/blockbustr-$(date +%Y%m%d-%H%M%S).dump"
# Write to a temporary name first, so a failed dump never looks like a backup.
"$ENGINE" exec "$PG_CONTAINER" pg_dump -U blockbustr -d blockbustr --format=custom >"$out.part"
mv "$out.part" "$out"
echo "wrote $out ($(du -h "$out" | cut -f1))"

# Keep the newest KEEP dumps.
ls -1t "$BACKUP_DIR"/blockbustr-*.dump | tail -n +$((KEEP + 1)) | xargs -r rm --

# B2 settings left unset in the environment come from deploy/.env. Only the
# B2_ lines are read: the file isn't sourced, so nothing else in it runs.
for var in B2_BUCKET B2_ACCOUNT_ID B2_APPLICATION_KEY B2_PATH B2_KEEP_DAYS; do
	if [ -z "${!var:-}" ] && [ -f "$here/.env" ]; then
		# Last assignment wins; drop a CR and a trailing " # comment", as compose does.
		val=$(sed -n "s/^[[:space:]]*$var=//p" "$here/.env" | tail -n1 | sed -E 's/\r$//; s/[[:space:]]+#.*$//; s/[[:space:]]+$//')
		val=${val%\"}; val=${val#\"}; val=${val%\'}; val=${val#\'}
		[ -n "$val" ] && printf -v "$var" '%s' "$val"
	fi
done
[ -n "${B2_BUCKET:-}" ] || exit 0
: "${B2_ACCOUNT_ID:?B2_BUCKET is set but B2_ACCOUNT_ID isn't}"
: "${B2_APPLICATION_KEY:?B2_BUCKET is set but B2_APPLICATION_KEY isn't}"
B2_PATH=${B2_PATH:-blockbustr}
B2_KEEP_DAYS=${B2_KEEP_DAYS:-7}
remote="b2:$B2_BUCKET/${B2_PATH#/}"

# rclone takes the remote from RCLONE_CONFIG_B2_* (no rclone.conf); the key is
# passed through the environment, never on a command line.
export RCLONE_CONFIG_B2_TYPE=b2 RCLONE_CONFIG_B2_ACCOUNT="$B2_ACCOUNT_ID" RCLONE_CONFIG_B2_KEY="$B2_APPLICATION_KEY"
# hard_delete: rclone delete removes the files rather than hiding them, so
# pruned dumps stop costing storage without a bucket lifecycle rule.
export RCLONE_CONFIG_B2_HARD_DELETE=true
# No config file: skips rclone's "rclone.conf not found" notice on every run,
# and a host rclone.conf can't change what the remote means.
export RCLONE_CONFIG=/dev/null
rclone_() { # args, with $BACKUP_DIR at /data
	if [ "${RCLONE:-}" = host ]; then
		(cd "$BACKUP_DIR" && rclone "$@")
	else
		"$ENGINE" run --rm --security-opt label=disable -v "$BACKUP_DIR:/data" -w /data \
			-e RCLONE_CONFIG_B2_TYPE -e RCLONE_CONFIG_B2_ACCOUNT -e RCLONE_CONFIG_B2_KEY -e RCLONE_CONFIG_B2_HARD_DELETE -e RCLONE_CONFIG \
			docker.io/rclone/rclone:1 "$@"
	fi
}

rclone_ copyto "$(basename "$out")" "$remote/$(basename "$out")"
echo "uploaded to $remote/$(basename "$out")"
if [ "$B2_KEEP_DAYS" -gt 0 ]; then
	rclone_ delete "$remote" --min-age "${B2_KEEP_DAYS}d" --include 'blockbustr-*.dump'
fi
