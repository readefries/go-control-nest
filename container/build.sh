#!/bin/sh
# Build (and with `push`, publish) the nest-schedules image. Usage: build.sh [push]
# The Go toolchain comes from the sailfish-sdk distrobox (one-time setup there:
#   distrobox enter sailfish-sdk -- sudo apt-get install -y golang-go
# ); the binary is cross-compiled to a static linux/arm64 build, so the image is scratch.
# Needs `podman login codeberg.org` (token with write:package) for push.
set -eu
cd "$(dirname "$0")"
IMAGE=${IMAGE:-codeberg.org/readefries/nest-schedules}
TAG=${TAG:-$(date +%Y%m%d)}
rm -rf ctx && mkdir -p ctx
distrobox enter sailfish-sdk -- sh -c \
  "cd '$PWD/../service' && go test . && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags='-s -w' -o '$PWD/ctx/nestschedules' ."
podman build --platform linux/arm64 -t "$IMAGE:$TAG" -t "$IMAGE:latest" .
[ "${1:-}" = push ] && { podman push "$IMAGE:$TAG"; podman push "$IMAGE:latest"; }
echo "built $IMAGE:$TAG"
