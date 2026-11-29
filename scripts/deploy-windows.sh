#!/usr/bin/env bash
# Copies the Windows app sources to a Windows PC over SSH, then builds and installs it there.
# Usage: scripts/deploy-windows.sh <user@host>
set -euo pipefail

target="${1:?usage: scripts/deploy-windows.sh <user@host>}"
remote_dir="stupid-projects-src"

cd "$(dirname "$0")/.."
# The Windows OpenSSH default shell is cmd.exe; paths are relative to the user's profile.
ssh "$target" "if exist $remote_dir rmdir /s /q $remote_dir"
ssh "$target" "mkdir $remote_dir"
COPYFILE_DISABLE=1 tar -czf - --exclude bin --exclude obj windows Sources/StupidProjects/Web | ssh "$target" "tar -xzf - -C $remote_dir"
ssh "$target" "powershell -NoProfile -ExecutionPolicy Bypass -File $remote_dir\\windows\\install.ps1"
