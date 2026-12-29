#!/bin/sh
# Starts the container image as locked down as the cluster will run it, and
# checks that it serves, keeps its data across a restart and stops cleanly.
set -eu
image=$1 name=cheese-image-test
cleanup() { docker rm -f "$name" >/dev/null 2>&1 || true; docker volume rm "$name" >/dev/null 2>&1 || true; }
cleanup; trap cleanup EXIT
wait_ready() {
  for _ in $(seq 50); do
    curl -fs --noproxy localhost http://localhost:18081/healthz >/dev/null && return
    sleep 0.2
  done
  docker logs "$name"; echo "the image didn't start" >&2; exit 1
}
docker run -d --name "$name" --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v "$name:/data" -p 127.0.0.1:18081:8080 -e DEV_MAIL=1 -e HOST_EMAIL=host@example.com "$image" >/dev/null
wait_ready
test "$(docker inspect -f '{{.Config.User}}' "$name")" = 65532:65532
docker stop -t 10 "$name" >/dev/null
test "$(docker inspect -f '{{.State.ExitCode}}' "$name")" = 0
docker cp "$name:/data" - | tar -t | grep -q 'backups/.*\.db'
docker start "$name" >/dev/null
wait_ready
echo "The image runs read-only as a normal user, stops cleanly and starts again."
