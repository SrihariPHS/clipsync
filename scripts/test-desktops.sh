#!/bin/sh
# Three disposable X11 desktops and an independent DNS-addressed relay.
set -eu
cd "$(dirname "$0")/.."
case "$(docker info --format '{{.Architecture}}')" in
  aarch64|arm64) arch=arm64 ;;
  x86_64|amd64) arch=amd64 ;;
  *) echo "Unsupported Docker CPU" >&2; exit 1 ;;
esac
binary="$PWD/build/cross-device/clipsync-linux-$arch"
test -x "$binary" || { echo "Run make daemon-all first" >&2; exit 1; }
network=$(docker network create "clipsync-test-$$")
relay=
clients=
cleanup() {
  if [ -n "$clients" ]; then docker stop -t 1 "$clients" >/dev/null; fi
  if [ -n "$relay" ]; then docker stop -t 1 "$relay" >/dev/null; fi
  docker network rm "$network" >/dev/null
}
trap cleanup EXIT
start() {
  docker run -d --rm --network "$network" -v "$binary:/bin/clipsync:ro" "$@"
}
relay=$(start --network-alias clips.example.test debian:bookworm-slim sh -ec '
  clipsync init relay :43821
  exec clipsync run --relay')
clients=$(start debian:bookworm-slim sleep 300)
docker exec "$clients" sh -ec '
  apt-get update -qq
  apt-get install -y -qq --no-install-recommends xvfb xclip python3 >/dev/null'
for i in 1 2 3; do
  docker exec -d "$clients" Xvfb ":$i" -screen 0 800x600x24 -nolisten tcp
  docker exec "$relay" clipsync invite |
    docker exec -i -e CLIPSYNC_DIR="/tmp/profile$i" "$clients" clipsync join "desktop$i" clips.example.test
  docker exec -d -e DISPLAY=":$i" -e CLIPSYNC_DIR="/tmp/profile$i" "$clients" clipsync run
done
sleep 2
docker exec "$relay" clipsync status
docker exec -i "$clients" python3 - <<'PY'
import base64
import subprocess
import time

def clipboard(n, mime, data=None):
    command = ['xclip', '-display', f':{n}', '-selection', 'clipboard', '-t', mime]
    if data is not None:
        subprocess.run(command + ['-i'], input=data, check=True, timeout=2)
    else:
        return subprocess.run(command + ['-o'], stdout=subprocess.PIPE,
                              stderr=subprocess.DEVNULL, timeout=2).stdout

png = base64.b64decode('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=')
for source, mime, data in [(2, 'UTF8_STRING', 'first 🌏'.encode()),
                           (3, 'UTF8_STRING', b'reverse'), (1, 'image/png', png)]:
    start = time.monotonic()
    clipboard(source, mime, data)
    while time.monotonic() - start < 4:
        if all(clipboard(n, mime) == data for n in (1, 2, 3)):
            break
        time.sleep(.01)
    else:
        raise SystemExit(f'{mime} from desktop {source} did not arrive')
    print(mime, round(1000 * (time.monotonic() - start)), 'ms')
PY
