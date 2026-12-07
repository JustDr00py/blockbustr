# Deploying blockbustr

`docker-compose.yml` runs blockbustr with PostgreSQL 17 and Redis 8.

Everything happens in `deploy/`: compose reads `.env` from the compose file's directory, so the settings live in `deploy/.env` (gitignored).

```bash
cd deploy
cp .env.example .env                                 # admin user, POSTGRES_PASSWORD, BLOCKBUSTR_SECRET_KEY, MEDIA_DIR…
mkdir -p data/config data/cache
cp ../config.example.yaml data/config/config.yaml    # set the libraries (paths under /media)
docker compose up -d --build                         # docker
# podman-compose -f docker-compose.yml -f docker-compose.podman.yml up -d --build   # rootless podman
docker compose ps                                    # all three should be healthy
curl -s localhost:8096/healthz
```

Running compose from elsewhere, pass the file: `docker compose --env-file deploy/.env -f deploy/docker-compose.yml …`. If the first start logs `no users exist; set BLOCKBUSTR_ADMIN_USERNAME…`, the container didn't get `.env`; check with `docker compose config | grep BLOCKBUSTR_ADMIN`.

| Variable (in `deploy/.env`) | Default | Purpose |
|---|---|---|
| `POSTGRES_PASSWORD` | `blockbustr` | Database password (change it) |
| `BLOCKBUSTR_ADMIN_USERNAME` / `BLOCKBUSTR_ADMIN_PASSWORD` | — | Administrator created on first start. While set, the password is re-applied on every start, which is how you recover a lost password |
| `BLOCKBUSTR_PORT` | `8096` | Host port. The recon stack also uses 8096, so pick another to run both |
| `MEDIA_DIR` | `~/Videos` | Media library, mounted read-only at `/media` |
| `RENDER_GID` | `video` | Host `render` group GID, if `/dev/dri/renderD128` isn't world-accessible |
| `POSTGRES_PORT` / `REDIS_PORT` | `5432` / `6379` | Loopback-only ports for host tools (migrations, sqlc, `make test-integration`) |

- Redis has no persistence by design: it only holds caches and session state that can be rebuilt from Postgres (DESIGN §5).
- The image runs as non-root uid 1000, and the container healthcheck is `blockbustr -healthcheck`.
- Migrations run automatically on start. Run them by hand with `podman exec blockbustr_blockbustr_1 /app/blockbustr -config /config/config.yaml -migrate status` (or `up`, `down`, `down-all`).
- **podman-compose:** `up -d --build` does not replace a running container. After code changes run (in `deploy/`) `podman-compose -f docker-compose.yml -f docker-compose.podman.yml build blockbustr && podman-compose -f docker-compose.yml -f docker-compose.podman.yml up -d --force-recreate blockbustr`. podman-compose reads `.env` from the current directory, so run it in `deploy/` too.
- **Rootless podman needs `docker-compose.podman.yml`** (`userns_mode: keep-id`). Without it the container user can't write `deploy/data/cache` (`mkdir /cache/images: permission denied`). `PODMAN_USERNS=keep-id` in the environment is *not* passed through by podman-compose.

## Self-hosted AIOStreams (optional)

The `aiostreams` profile runs a private [AIOStreams](https://github.com/Viren070/AIOStreams) next to blockbustr, so you don't depend on a public instance's rate limits or uptime. It's off by default; a plain `docker compose up -d` never starts it. blockbustr has no usenet client of its own: usenet sources (TorBox, Easynews…) come in through AIOStreams as ordinary HTTP streams.

1. In `deploy/.env`, set `AIOSTREAMS_SECRET_KEY` (`openssl rand -hex 32`; it can't be changed after the first run) and `AIOSTREAMS_BASE_URL` (the URL you'll open it at; defaults to `http://localhost:3000`). `AIOSTREAMS_AUTH=user:pass` restricts who can use the instance.
2. `mkdir -p data/aiostreams && docker compose --profile aiostreams up -d`
3. Open the instance (`http://127.0.0.1:3000` on the server, or over SSH/Tailscale; the port is bound to loopback), create a configuration with your debrid and usenet services, and copy its manifest URL.
4. In blockbustr's admin UI (Addons), add that manifest URL with the host replaced by `http://aiostreams:3000`, so blockbustr reaches it over the compose network.

**With Cloudflare Tunnel**, the profiles combine: `docker compose --profile tunnel --profile aiostreams up -d`. In the Zero Trust dashboard, add a second public hostname to the same tunnel (say `aio.example.com`) with service `http://aiostreams:3000`, and set `AIOSTREAMS_BASE_URL=https://aio.example.com`. No second token is needed; with the profile off, that hostname answers 502.

## Backups

Postgres holds everything that matters: libraries, items, users, tokens, watch state, addons and debrid accounts. Redis has no persistence and is rebuilt from Postgres (a test empties it and checks that clients see exactly the same answers: `TestRedisRebuildFromPostgres`). The cache directory (`deploy/data/cache`: images, subtitles, transcode segments) is downloaded or generated again on demand.

Back up three things:
1. **The database**, with `deploy/backup.sh`. It runs `pg_dump --format=custom` inside the Postgres container and keeps the newest `KEEP` dumps (default 7, a week of nightly dumps) in `BACKUP_DIR` (default `deploy/backups/`, gitignored).
2. **`deploy/.env`**, and above all `BLOCKBUSTR_SECRET_KEY`. Addon URLs and debrid API keys are sealed with it in the database, so a restored database without the same key can't use them; they have to be entered again. Keep a copy somewhere other than the backups.
3. **`deploy/data/config/config.yaml`**, if you edited it.
4. **`deploy/data/aiostreams/`** and `AIOSTREAMS_SECRET_KEY`, if you run the [AIOStreams profile](#self-hosted-aiostreams-optional). Its saved configurations live in that SQLite database, sealed with that key.

```bash
deploy/backup.sh                                  # → deploy/backups/blockbustr-20261007-095908.dump
BACKUP_DIR=/mnt/nas/blockbustr KEEP=30 deploy/backup.sh
```

**Nightly, as a systemd user timer** (rootless podman runs under your user):

```ini
# ~/.config/systemd/user/blockbustr-backup.service
[Unit]
Description=blockbustr database backup

[Service]
Type=oneshot
Environment=BACKUP_DIR=%h/blockbustr-backups
ExecStart=%h/Documents/blockbustr/deploy/backup.sh

# ~/.config/systemd/user/blockbustr-backup.timer
[Unit]
Description=Nightly blockbustr database backup

[Timer]
OnCalendar=*-*-* 03:30
Persistent=true

[Install]
WantedBy=timers.target
```

```bash
systemctl --user daemon-reload && systemctl --user enable --now blockbustr-backup.timer
loginctl enable-linger "$USER"     # run user timers while you're logged out
```

With docker, a crontab line does the same (rootless docker: your own crontab, with `DOCKER_HOST=unix:///run/user/<uid>/docker.sock` set at the top):

```
30 3 * * * /path/to/blockbustr/deploy/backup.sh >>/path/to/blockbustr/deploy/backups/backup.log 2>&1
```

**Offsite copies on Backblaze B2.** Create a private bucket and an application key limited to it (B2 web UI: *Application Keys → Add a New Application Key*, read and write), then add to `deploy/.env`:

```bash
B2_BUCKET=my-blockbustr-backups
B2_ACCOUNT_ID=<keyID>              # the application key's keyID
B2_APPLICATION_KEY=<applicationKey>
# B2_PATH=blockbustr               # folder in the bucket
# B2_KEEP_DAYS=7                   # delete remote dumps older than this; 0 keeps all
```

Every `backup.sh` run then uploads its new dump to `b2:<bucket>/<B2_PATH>/` and deletes remote dumps older than `B2_KEEP_DAYS`. The upload runs in a throwaway `rclone/rclone` container, so the server needs nothing installed and no root (`RCLONE=host` uses an rclone on the host instead). A failed upload makes the run fail, so the timer or cron shows it, but the local dump is kept. Don't put `deploy/.env` in the same bucket: it holds `BLOCKBUSTR_SECRET_KEY` and the B2 key itself.

To restore on a new server from B2, fetch a dump into `deploy/backups/` and run `restore.sh` on it:

```bash
cd deploy && set -a && . ./.env && set +a
docker run --rm -v "$PWD/backups:/data" -e RCLONE_CONFIG_B2_TYPE=b2 \
  -e RCLONE_CONFIG_B2_ACCOUNT="$B2_ACCOUNT_ID" -e RCLONE_CONFIG_B2_KEY="$B2_APPLICATION_KEY" \
  docker.io/rclone/rclone:1 copy "b2:$B2_BUCKET/${B2_PATH:-blockbustr}" /data --max-age 2d
./restore.sh
```

**Restore** with `deploy/restore.sh` (podman or docker, run on the server):

```bash
deploy/restore.sh                                                  # the newest dump in deploy/backups
deploy/restore.sh deploy/backups/blockbustr-20261007-095908.dump   # a given one
```

It asks before changing anything, then:

1. dumps the current database to `pre-restore-<time>.dump` in the backup directory, so a wrong restore can be undone by restoring that file (`SKIP_BACKUP=1` skips it);
2. stops blockbustr, drops the database and creates it again, and loads the dump;
3. restarts Redis, so no cached access token or query result outlives the restored database, and starts blockbustr, which runs any migrations newer than the dump.

Dropping the database rather than restoring over it (`pg_restore --clean`) matters when the dump is older than the database: `--clean` only removes what the dump contains, so a table a newer migration created survives, and that migration then fails on start (`relation … already exists`). `YES=1` skips the question; `BACKUP_DIR` picks where dumps are found; `PG_CONTAINER`, `APP_CONTAINER` and `REDIS_CONTAINER` override the containers it finds. To check a dump without touching the live database, restore it into a scratch database (`CREATE DATABASE blockbustr_check`) and compare `SELECT count(*) FROM items`.
