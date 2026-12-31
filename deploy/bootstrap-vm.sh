#!/usr/bin/env bash
# Prepares a fresh Ubuntu 24.04 server for alchemica. Run it once, on the server, with sudo:
#
#   sudo bash bootstrap-vm.sh
#
# It installs Docker Engine and Compose (from Docker's own repository), gives Docker room for one
# small network per job, turns on a firewall (SSH, HTTP, HTTPS only) and automatic security
# updates, adds swap if there is none, and lets your user run docker. Safe to run again.
set -euo pipefail

say() { printf '\033[1;35m⚗ %s\033[0m\n' "$*"; }
[ "$(id -u)" -eq 0 ] || { echo "Run it with sudo: sudo bash $0" >&2; exit 1; }
. /etc/os-release
[ "${ID:-}" = ubuntu ] || say "Warning: written for Ubuntu 24.04; this is ${PRETTY_NAME:-unknown}."

say "Packages…"
export DEBIAN_FRONTEND=noninteractive
apt-get update -y -q
apt-get install -y -q ca-certificates curl gnupg ufw unattended-upgrades git

if ! command -v docker >/dev/null 2>&1; then
  say "Docker Engine and Compose…"
  install -m 0755 -d /etc/apt/keyrings
  curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
  chmod a+r /etc/apt/keyrings/docker.asc
  echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu ${VERSION_CODENAME} stable" \
    > /etc/apt/sources.list.d/docker.list
  apt-get update -y -q
  apt-get install -y -q docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
fi

if [ ! -f /etc/docker/daemon.json ]; then
  say "Docker: room for many per-job networks, compact logs…"
  mkdir -p /etc/docker
  cat > /etc/docker/daemon.json <<'JSON'
{
  "default-address-pools": [{ "base": "10.200.0.0/16", "size": 28 }],
  "log-driver": "local"
}
JSON
  systemctl restart docker
else
  say "Docker: /etc/docker/daemon.json exists; leaving it (it needs default-address-pools, see ROLLOUT.md)."
fi
systemctl enable --now docker >/dev/null

say "Firewall: SSH, HTTP (certificates) and HTTPS…"
ufw allow OpenSSH >/dev/null
ufw allow 80/tcp >/dev/null
ufw allow 443/tcp >/dev/null
ufw --force enable >/dev/null

say "Automatic security updates…"
printf 'APT::Periodic::Update-Package-Lists "1";\nAPT::Periodic::Unattended-Upgrade "1";\n' > /etc/apt/apt.conf.d/20auto-upgrades

if ! swapon --show | grep -q .; then
  say "4 GB of swap (builds and tests can spike)…"
  fallocate -l 4G /swapfile && chmod 600 /swapfile && mkswap /swapfile >/dev/null && swapon /swapfile
  grep -q '^/swapfile' /etc/fstab || echo '/swapfile none swap sw 0 0' >> /etc/fstab
fi

owner="${SUDO_USER:-root}"
if [ "$owner" != root ]; then
  usermod -aG docker "$owner"
fi
install -d -o "$owner" -g "$owner" /opt/alchemica

say "Done: $(docker --version), $(docker compose version)."
echo "Next, from your computer:  deploy/ship.sh ${owner}@<this server>"
[ "$owner" != root ] && echo "(Sign out and in again so '$owner' can use docker without sudo.)"
exit 0
