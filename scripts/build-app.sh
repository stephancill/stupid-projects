#!/usr/bin/env bash
# Builds .build/StupidProjects.app: the Swift menu bar app plus the Go server (`server/`), which serves the web
# app and discovers projects. Needs Xcode's Swift toolchain and Go (`brew install go`).
set -euo pipefail

cd "$(dirname "$0")/.."

swift build -c release

case "$(uname -m)" in
  arm64) goarch=arm64 ;;
  *) goarch=amd64 ;;
esac
(cd server && GOOS=darwin GOARCH="$goarch" go build -ldflags "-s -w" -o ../.build/stupid-projects-server .)

app_dir=".build/StupidProjects.app"
contents_dir="$app_dir/Contents"
macos_dir="$contents_dir/MacOS"

rm -rf "$app_dir"
mkdir -p "$macos_dir"

cp Resources/Info.plist "$contents_dir/Info.plist"
cp .build/release/StupidProjects "$macos_dir/StupidProjects"
cp .build/stupid-projects-server "$macos_dir/stupid-projects-server"

# Sign the server first, then the bundle, so both carry the ad-hoc signature.
codesign --force --sign - "$macos_dir/stupid-projects-server"
codesign --force --deep --sign - "$app_dir"

echo "Built $app_dir"
