#!/usr/bin/env bash
# Builds the stupid projects server for a Linux computer and installs it there over SSH as a systemd service,
# served over HTTPS by Tailscale. The user needs passwordless sudo.
# Usage: scripts/deploy-linux.sh <user@host> [https port, 443 by default]
set -euo pipefail

target="${1:?usage: scripts/deploy-linux.sh <user@host> [https port]}"
https_port="${2:-443}"
[[ "$https_port" =~ ^[0-9]+$ ]] || { echo "The port must be a number" >&2; exit 1; }

cd "$(dirname "$0")/.."

case "$(ssh "$target" uname -m)" in
  aarch64) goarch=arm64 ;;
  x86_64) goarch=amd64 ;;
  *) echo "Unsupported processor" >&2; exit 1 ;;
esac
mkdir -p .build
(cd server && GOOS=linux GOARCH="$goarch" go build -ldflags "-s -w" -o ../.build/stupid-projects-linux .)

ssh "$target" 'mkdir -p ~/.local/bin'
scp -q .build/stupid-projects-linux "$target:.local/bin/stupid-projects-server.new"
ssh "$target" "https_port=$https_port bash -s" <<'REMOTE'
set -euo pipefail
mv ~/.local/bin/stupid-projects-server.new ~/.local/bin/stupid-projects-server
chmod 755 ~/.local/bin/stupid-projects-server
sudo -n tee /etc/systemd/system/stupid-projects.service >/dev/null <<UNIT
[Unit]
Description=stupid projects
After=network-online.target
Wants=network-online.target

[Service]
User=$USER
ExecStart=$HOME/.local/bin/stupid-projects-server
Restart=always
RestartSec=5
MemoryMax=128M

[Install]
WantedBy=multi-user.target
UNIT
sudo -n systemctl daemon-reload
sudo -n systemctl enable -q stupid-projects.service
sudo -n systemctl restart stupid-projects.service
sudo -n tailscale serve --bg --https="$https_port" http://127.0.0.1:7447 >/dev/null
sleep 3
systemctl is-active stupid-projects.service
echo "Web app: $(~/.local/bin/stupid-projects-server --https-url)"
echo "Password, until a passkey is registered: ~/.local/share/stupid-projects/web-password on that computer"
REMOTE
