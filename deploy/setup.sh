#!/usr/bin/env bash
# Sluice: server setup for Ubuntu 22.04/24.04. Safe on a shared VM:
#   - a single static binary at /opt/sluice/app/sluice (no runtime to install)
#   - runs as its own user `sluice`, bound to 127.0.0.1 only
#   - Caddy gets one site file in /etc/caddy/sites/ (Caddy must already import that folder)
#   - CI deploys through a separate `sluicedeploy` user whose key can only run the release script
#
# Usage (as root, from a source checkout):
#   sudo SLUICE_DOMAIN=sluice.example.com [SLUICE_BINARY=./sluice] ./deploy/setup.sh
# SLUICE_BINARY (default: ./sluice in the checkout, if present) installs a linux binary now;
# without one, the next CI deploy installs it. Re-running is safe.
set -euo pipefail
DOMAIN="${SLUICE_DOMAIN:?set SLUICE_DOMAIN, e.g. sluice.example.com}"
PORT="${SLUICE_PORT:-8787}"
ROOT=/opt/sluice
APP=$ROOT/app
DATA=/var/lib/sluice
ETC=/etc/sluice
SRC="$(cd "$(dirname "$0")/.." && pwd)"
BIN="${SLUICE_BINARY:-$SRC/sluice}"
say() { printf '\n==> %s\n' "$*"; }
[ "$(id -u)" -eq 0 ] || { echo "run as root"; exit 1; }

say "user + directories"
id sluice >/dev/null 2>&1 || useradd --system --home-dir "$DATA" --shell /usr/sbin/nologin sluice
install -d -m 0755 "$ROOT" "$ROOT/bin" "$APP"
install -d -m 0700 -o sluice -g sluice "$DATA"
install -d -m 0750 -o root -g sluice "$ETC"

if [ -f "$BIN" ]; then
  say "binary $BIN -> $APP/sluice"
  ver=$(timeout 10 "$BIN" version) || { echo "$BIN does not run on this host (wrong GOARCH?)"; exit 1; }
  install -m 0755 -o root -g root "$BIN" "$APP/sluice.new" && mv "$APP/sluice.new" "$APP/sluice"
  echo "setup-$ver" > "$APP/RELEASE"
  chown -R root:root "$APP"; chmod -R a+rX "$APP"
fi

if [ ! -f "$ETC/env" ]; then
  say "writing $ETC/env template; fill it in, then: systemctl restart sluice"
  cat > "$ETC/env" <<EOF
SLUICE_PORT=$PORT
SLUICE_PUBLIC_URL=https://$DOMAIN
# Upstream API keys, comma-separated (env-managed accounts); more can be added in the portal.
# SLUICE_ANTHROPIC_API_KEYS=
# SLUICE_OPENAI_API_KEYS=
# Optional: email approved keys through any SMTP server.
# SLUICE_SMTP_URL=smtp://user:password@smtp.example.com:587
# SLUICE_EMAIL_FROM=sluice@$DOMAIN
# SLUICE_TIMEZONE=UTC
EOF
fi
chown root:sluice "$ETC/env"; chmod 0640 "$ETC/env"

say "systemd service"
cat > /etc/systemd/system/sluice.service <<EOF
[Unit]
Description=Sluice
After=network-online.target
Wants=network-online.target

[Service]
User=sluice
Group=sluice
WorkingDirectory=$APP
EnvironmentFile=$ETC/env
Environment=SLUICE_DATA_DIR=$DATA
# Go's GC works to stay under this soft limit, well before the cgroup's hard MemoryMax.
Environment=GOMEMLIMIT=200MiB
ExecStart=$APP/sluice serve
Restart=always
RestartSec=3
MemoryMax=256M
LimitNOFILE=65536
UMask=0077
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=$DATA
# Listens on 127.0.0.1:$PORT (> 1024) and makes outbound HTTPS: needs no capabilities,
# devices or kernel interfaces. A static Go binary never maps writable+executable memory.
CapabilityBoundingSet=
AmbientCapabilities=
PrivateDevices=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectKernelLogs=true
ProtectControlGroups=true
ProtectClock=true
ProtectHostname=true
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=true
RestrictRealtime=true
RestrictSUIDSGID=true
LockPersonality=true
MemoryDenyWriteExecute=true
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallFilter=~@privileged @resources
# A filtered syscall fails with EPERM instead of killing the process with SIGSYS.
SystemCallErrorNumber=EPERM

[Install]
WantedBy=multi-user.target
EOF
started=0
[ -x "$APP/sluice" ] && started=1
systemctl daemon-reload
systemctl enable sluice >/dev/null 2>&1
if [ "$started" -eq 1 ]; then systemctl restart sluice; fi

say "caddy site $DOMAIN"
[ -d /etc/caddy/sites ] || { echo "Caddy with 'import /etc/caddy/sites/*.caddy' is required"; exit 1; }
# Access log: Caddy writes and rolls it itself. Created up front as the caddy user, because
# `caddy validate` (run as root below) could otherwise create it owned by root.
LOGDIR=/var/log/caddy
if id caddy >/dev/null 2>&1; then
  [ -d "$LOGDIR" ] || install -d -m 0755 -o caddy -g caddy "$LOGDIR"
  runuser -u caddy -- test -w "$LOGDIR" || chown caddy:caddy "$LOGDIR"
  [ -e "$LOGDIR/sluice-access.log" ] || install -m 0600 -o caddy -g caddy /dev/null "$LOGDIR/sluice-access.log"
else
  install -d -m 0755 "$LOGDIR"
fi
cat > /etc/caddy/sites/sluice.caddy <<EOF
$DOMAIN {
	encode zstd gzip
	header {
		Strict-Transport-Security "max-age=31536000; includeSubDomains"
		Referrer-Policy strict-origin-when-cross-origin
		-Server
	}
	# JSON access log without credentials: API keys and portal session cookies, both ways.
	log {
		output file $LOGDIR/sluice-access.log {
			roll_size 50MiB
			roll_keep 5
		}
		format filter {
			wrap json
			fields {
				request>headers>Authorization delete
				request>headers>Proxy-Authorization delete
				request>headers>Cookie delete
				request>headers>X-Api-Key delete
				resp_headers>Set-Cookie delete
			}
		}
	}
	reverse_proxy 127.0.0.1:$PORT {
		flush_interval -1
		transport http {
			read_timeout 10m
			write_timeout 10m
		}
	}
}
EOF
caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile >/dev/null
systemctl reload caddy

say "release script + CI deploy user (sluicedeploy)"
install -m 0755 -o root -g root "$SRC/deploy/release.sh" "$ROOT/bin/release"
install -m 0644 -o root -g root "$SRC/deploy/validate_release.py" "$ROOT/bin/validate_release.py"
id sluicedeploy >/dev/null 2>&1 || useradd --system --create-home --shell /bin/bash sluicedeploy
echo "sluicedeploy ALL=(root) NOPASSWD: $ROOT/bin/release" > /etc/sudoers.d/sluice-deploy
chmod 0440 /etc/sudoers.d/sluice-deploy; visudo -cf /etc/sudoers.d/sluice-deploy >/dev/null
install -d -m 0700 -o sluicedeploy -g sluicedeploy ~sluicedeploy/.ssh
if [ -n "${SLUICE_CI_PUBKEY:-}" ]; then
  echo "command=\"sudo $ROOT/bin/release\",no-pty,no-port-forwarding,no-agent-forwarding,no-X11-forwarding,no-user-rc $SLUICE_CI_PUBKEY" \
    > ~sluicedeploy/.ssh/authorized_keys
  chown sluicedeploy:sluicedeploy ~sluicedeploy/.ssh/authorized_keys; chmod 0600 ~sluicedeploy/.ssh/authorized_keys
fi

say "nightly backup (database + encryption key file)"
cat > /usr/local/sbin/sluice-backup <<'EOF'
#!/usr/bin/env bash
# Consistent copy of the sluice database into /var/backups/sluice; keeps the 7 newest.
# The encryption key file never changes, so it is stored once, as keys/<sha256>.key.
# These copies live on the VM's own disk only: off-VM copies need a storage destination
# (not configured yet).
set -euo pipefail
[ -x /opt/sluice/app/sluice ] || { echo "sluice-backup: /opt/sluice/app/sluice missing (not deployed yet)" >&2; exit 1; }
dst=/var/backups/sluice; install -d -m 0700 "$dst"
f="$dst/sluice-$(date +%Y%m%d-%H%M).sqlite"
tmp=/var/lib/sluice/backup.tmp; rm -f "$tmp"
# Same user and environment as the service, so the binary finds the data dir and encryption key.
systemd-run --quiet --wait --collect --pipe -p User=sluice -p Group=sluice \
  -p EnvironmentFile=/etc/sluice/env -p Environment=SLUICE_DATA_DIR=/var/lib/sluice /opt/sluice/app/sluice backup "$tmp"
mv "$tmp" "$f"; chown root:root "$f"; chmod 0600 "$f"
install -d -m 0700 -o root -g root "$dst/keys"
store_key() {
  local k
  k="$dst/keys/$(sha256sum "$1" | cut -d' ' -f1).key"
  [ -f "$k" ] || install -m 0600 -o root -g root "$1" "$k"
}
[ ! -f /var/lib/sluice/sluice.sqlite.key ] || store_key /var/lib/sluice/sluice.sqlite.key
# Older backups kept a copy of the key beside each file: fold those into keys/.
for k in "$dst"/sluice-*.sqlite.key; do
  [ -f "$k" ] || continue
  store_key "$k"; rm -f "$k"
done
find "$dst" -maxdepth 1 -name 'sluice-*.sqlite' | sort -r | tail -n +8 | xargs -r rm -f --
EOF
chmod 0750 /usr/local/sbin/sluice-backup
echo "47 3 * * * root /usr/local/sbin/sluice-backup" > /etc/cron.d/sluice

if [ "$started" -eq 0 ]; then
  say "no sluice binary yet: push to main (CI deploy) or re-run with SLUICE_BINARY=/path/to/sluice"
  exit 0
fi
say "health"
for _ in $(seq 1 20); do curl -fsS -m 3 "http://127.0.0.1:$PORT/health" && { echo; exit 0; }; sleep 1; done
journalctl -u sluice -n 30 --no-pager; exit 1
