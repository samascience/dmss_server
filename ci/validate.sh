#!/usr/bin/env bash
# Real-Docker validation of the DMSS camera server image and Compose file.
#
# Meant for a disposable Debian or Ubuntu machine such as a GitHub-hosted runner
# (see .github/workflows/docker-validation.yml). Every secret is synthetic and
# generated here. Neither a recorder nor the vendor cloud is contacted: the real
# bridge only ever runs with an empty template or empty input, which it rejects
# before any network access, and the healthy path uses the stand-in in
# ci/fakebridge.
#
# It is destructive: it creates and deletes private/ and .env in the checkout,
# force-removes the containers and network of the Compose project
# dmss-camera-server, and uses ports 8080, 8081 and 18080. It therefore refuses to
# run unless DMSS_CI_VALIDATE=yes, and also when private/ or .env exists or the
# Compose project already has containers.
set -u -o pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1
ROOT=$PWD
if [ "${DMSS_CI_VALIDATE:-}" != yes ]; then
  echo "refusing to run: this script removes the Docker Compose project dmss-camera-server, creates and deletes private/ and .env in $ROOT and uses ports 8080, 8081 and 18080. Run it only on a disposable machine, with DMSS_CI_VALIDATE=yes." >&2
  exit 2
fi
if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
  echo "refusing to run: cannot talk to a Docker daemon" >&2
  exit 2
fi
if [ -e private ] || [ -e .env ]; then
  echo "refusing to run: private/ or .env already exists in $ROOT; use a clean checkout (this is meant for CI)" >&2
  exit 2
fi
if [ -n "$(docker ps -aq --filter label=com.docker.compose.project=dmss-camera-server)" ]; then
  echo "refusing to run: the Compose project dmss-camera-server already has containers on this Docker host (a real stack?)" >&2
  exit 2
fi
WORK=$(mktemp -d)
umask 022

PASSES=0
FAILURES=()
UP_PID=
BUSY_PID=
LAN_IP=
IMAGE=

ok() { PASSES=$((PASSES + 1)); echo "PASS  $*"; }
bad() { FAILURES+=("$*"); echo "FAIL  $*"; }
step() { printf '\n=== %s\n' "$*"; }
note() { echo "      $*"; }
# shellcheck disable=SC2001
indent() { sed 's/^/      | /' <<<"$1" | head -n "${2:-15}"; }

# expect DESCRIPTION COMMAND...: passes when the command succeeds.
expect() { local desc=$1; shift; if "$@" >/dev/null 2>&1; then ok "$desc"; else bad "$desc"; fi; }
# refuse DESCRIPTION COMMAND...: passes when the command fails.
refuse() { local desc=$1; shift; if "$@" >/dev/null 2>&1; then bad "$desc"; else ok "$desc"; fi; }
expect_eq() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (want '$2', got '$3')"; fi; }
expect_re() { if grep -Eq -- "$2" <<<"$3"; then ok "$1"; else bad "$1 (no match for /$2/)"; indent "$3"; fi; }
expect_no() { if grep -Eq -- "$2" <<<"$3"; then bad "$1 (unexpected match for /$2/)"; else ok "$1"; fi; }
# absent DESCRIPTION TEXT: the synthetic password must not appear in TEXT. Empty TEXT
# fails, because a check that searched nothing would prove nothing.
absent() {
  if [ -z "$2" ]; then bad "$1 (there was nothing to search, so the check proves nothing)"
  elif grep -Fq -- "$SYN_PASS" <<<"$2"; then bad "$1 (the synthetic password was found)"
  else ok "$1"; fi
}

# wait_for SECONDS DESCRIPTION COMMAND...: polls once a second until it succeeds.
wait_for() {
  local secs=$1 desc=$2 i
  shift 2
  for ((i = 0; i < secs; i++)); do
    if "$@" >/dev/null 2>&1; then ok "$desc"; return 0; fi
    sleep 1
  done
  bad "$desc (not within ${secs}s)"
  return 1
}

dc() { docker compose "$@"; }
dcf() { docker compose -f compose.yaml -f ci/compose.fake.yaml "$@"; }
cid() {
  docker ps -aq --filter label=com.docker.compose.project=dmss-camera-server \
    --filter label=com.docker.compose.service=camera-server | head -n 1
}
logs() { docker logs "$(cid)" 2>&1; }
log_has() { logs | grep -E -- "$1" >/dev/null; }
health_is() { [ "$(docker inspect -f '{{.State.Health.Status}}' "$(cid)")" = "$1" ]; }
probe() { docker exec "$(cid)" /usr/local/bin/camera-server healthcheck; }
inspect() { docker inspect -f "$1" "$(cid)"; }

# A foreground 'docker compose up' is started in its own session (setsid) so that a
# signal can reach its whole process group, as a terminal's Ctrl-C does: the docker
# CLI neither exits on a signal sent to it alone nor passes it on to the compose plugin.
alive() { local st; st=$(ps -o stat= -p "$1" 2>/dev/null | tr -d ' '); [ -n "$st" ] && [ "${st#Z}" = "$st" ]; }
group_of() { ps -o pgid= -p "$1" 2>/dev/null | tr -d ' '; }
UP_ENDED=
UP_STATUS=
# stop_up SIGNAL: sends SIGNAL to the foreground 'docker compose up', waits up to 30 s,
# then forces it, so that a failed expectation can never hang the job.
stop_up() {
  local sig=$1 g="" i
  UP_ENDED=no
  UP_STATUS=
  [ -n "$UP_PID" ] || return 0
  if alive "$UP_PID"; then
    g=$(group_of "$UP_PID")
    if [ -n "$g" ] && [ "$g" != "$(group_of $$)" ]; then kill -s "$sig" -- "-$g" 2>/dev/null; else kill -s "$sig" "$UP_PID" 2>/dev/null; fi
    for ((i = 0; i < 30; i++)); do alive "$UP_PID" || break; sleep 1; done
    if alive "$UP_PID"; then
      if [ -n "$g" ] && [ "$g" != "$(group_of $$)" ]; then kill -s KILL -- "-$g" 2>/dev/null; else kill -s KILL "$UP_PID" 2>/dev/null; fi
      sleep 1
    else
      UP_ENDED=yes
    fi
  else
    UP_ENDED=yes
  fi
  wait "$UP_PID" 2>/dev/null
  UP_STATUS=$?
  UP_PID=
}

reset_stack() {
  stop_up TERM
  docker ps -aq --filter label=com.docker.compose.project=dmss-camera-server | xargs -r docker rm -f >/dev/null 2>&1
  docker network rm dmss-camera-server_default >/dev/null 2>&1
  return 0
}

cleanup() {
  [ -z "$BUSY_PID" ] || kill "$BUSY_PID" 2>/dev/null
  reset_stack
  rm -rf "$WORK" "$ROOT/private" "$ROOT/private.away" "$ROOT/.env"
}
trap cleanup EXIT

write_viewer() { printf '{"username":"%s","password":"%s"}\n' "$SYN_USER" "$SYN_PASS" >private/viewer.json; }
write_bridge() {
  printf '{"serial":"CI0000000001","username":"%s","password":"%s","cloud_username":"ci-cloud","cloud_user_key":"ci-key"}\n' \
    "$SYN_USER" "$SYN_PASS" >private/bridge.json
}
use_template() { cp examples/bridge.example.json private/bridge.json; }
replace_bridge() { # CONTENT: replaces the file with a new one (a new inode), as some editors do
  printf '%s\n' "$1" >private/bridge.json.new && chmod 644 private/bridge.json.new && mv -f private/bridge.json.new private/bridge.json
}
elf_machine() { od -An -tx1 -j18 -N2 "$1" | tr -d ' \n'; }
static_elf() { readelf -lW "$1" >"$WORK/readelf.txt" 2>&1 && ! grep -q INTERP "$WORK/readelf.txt"; }

SYN_USER=ci-user
SYN_PASS=ci-$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')

# ---------------------------------------------------------------------------
step "0. Environment"
uname -srm
docker version --format 'docker engine {{.Server.Version}} ({{.Server.Os}}/{{.Server.Arch}}), client {{.Client.Version}}'
docker compose version
docker buildx version
ARCH=$(dpkg --print-architecture)
note "runner architecture: $ARCH"
if [ "$ARCH" = amd64 ]; then OTHER=arm64 WANT_NATIVE=3e00 WANT_OTHER=b700; else OTHER=amd64 WANT_NATIVE=b700 WANT_OTHER=3e00; fi
refuse "nothing listens on 8080 or 18080 before the test" bash -c "ss -Hltn | awk '{print \$4}' | grep -E ':(8080|18080)\$'"
LAN_IP=$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for (i = 1; i <= NF; i++) if ($i == "src") {print $(i + 1); exit}}')
note "runner LAN address: ${LAN_IP:-none}"

# ---------------------------------------------------------------------------
step "1. Stand-in bridge for the healthy-flow test (built with the pinned Go image)"
GO_IMAGE=$(awk '/^FROM --platform=\$BUILDPLATFORM / {print $3; exit}' Dockerfile)
note "Go image: $GO_IMAGE"
mkdir -p "$WORK/bin"
if docker run --rm --user "$(id -u):$(id -g)" \
  -e CGO_ENABLED=0 -e GOTOOLCHAIN=local -e GOFLAGS=-buildvcs=false -e HOME=/tmp -e GOCACHE=/tmp/gocache \
  -v "$ROOT/ci/fakebridge:/src:ro" -v "$WORK/bin:/out" -w /src \
  "$GO_IMAGE" go build -trimpath -o /out/fakebridge . ; then
  ok "stand-in bridge built"
else
  bad "stand-in bridge build"
fi
export FAKEBRIDGE_BIN=$WORK/bin/fakebridge

# ---------------------------------------------------------------------------
step "2. docker compose build, as in the quick start (private files present, templates unedited)"
mkdir -m 700 private
cp examples/bridge.example.json private/bridge.json
cp examples/viewer.example.json private/viewer.json
chmod 644 private/*.json
expect "docker compose config accepts compose.yaml" dc config -q
cfg=$(dc config)
expect_re "the viewer is published on 127.0.0.1 only by default" 'host_ip: 127\.0\.0\.1' "$cfg"
expect_no "the recorder forward port 18080 is not mentioned in the Compose file" '18080' "$cfg"
started=$SECONDS
dc --progress plain build >"$WORK/build.log" 2>&1
rc=$?
tail -n 30 "$WORK/build.log"
note "build took $((SECONDS - started)) s"
expect_eq "docker compose build succeeds" 0 "$rc"
[ "$rc" -eq 0 ] || cat "$WORK/build.log"
IMAGE=$(docker image ls --format '{{.Repository}}:{{.Tag}}' --filter 'reference=dmss-camera-server*' | head -n 1)
note "image: ${IMAGE:-none}"
[ -n "$IMAGE" ] || { bad "no image was built"; echo "cannot continue"; exit 1; }
IMAGE_LAYERS=$(docker image inspect -f '{{json .RootFS.Layers}}' "$IMAGE")

# ---------------------------------------------------------------------------
step "3. Image contents and metadata"
expect_eq "image architecture is the runner's" "$ARCH" "$(docker image inspect -f '{{.Architecture}}' "$IMAGE")"
expect_eq "runs as the unprivileged user 65532:65532" "65532:65532" "$(docker image inspect -f '{{.Config.User}}' "$IMAGE")"
expect_eq "entrypoint is the supervisor" '["/usr/local/bin/camera-server"]' "$(docker image inspect -f '{{json .Config.Entrypoint}}' "$IMAGE")"
expect_eq "only the viewer port is exposed" '{"8080/tcp":{}}' "$(docker image inspect -f '{{json .Config.ExposedPorts}}' "$IMAGE")"
expect_re "a health check is defined" 'camera-server.*healthcheck' "$(docker image inspect -f '{{json .Config.Healthcheck.Test}}' "$IMAGE")"
note "environment: $(docker image inspect -f '{{json .Config.Env}}' "$IMAGE")"
expect_no "no private path is mentioned in the image history" 'private|bridge\.json|viewer\.json|\.env' "$(docker history --no-trunc --format '{{.CreatedBy}}' "$IMAGE")"

c=$(docker create "$IMAGE")
docker export "$c" >"$WORK/image-fs.tar"
docker rm "$c" >/dev/null
tar -tf "$WORK/image-fs.tar" >"$WORK/image-files.txt"
for f in usr/local/bin/camera-server usr/local/bin/camera-web usr/local/bin/dmss-bridge \
  usr/share/doc/dmss-camera-server/LICENSE \
  usr/share/doc/dmss-camera-server/licenses/dh-fwd/LICENSE \
  usr/share/doc/dmss-camera-server/licenses/golang.org/x/crypto/LICENSE \
  usr/share/doc/dmss-camera-server/licenses/golang.org/x/crypto/PATENTS; do
  expect "the image contains $f" grep -Fxq -- "$f" "$WORK/image-files.txt"
done
expect_no "no private files, templates or build files in the image" '(^|/)(private|\.env|bridge\.json|viewer\.json|bridge\.example\.json|viewer\.example\.json|Dockerfile|compose\.yaml)(/|$)' "$(cat "$WORK/image-files.txt")"
mkdir -p "$WORK/native"
tar -xf "$WORK/image-fs.tar" -C "$WORK/native" usr/local/bin
for b in camera-server camera-web dmss-bridge; do
  expect_eq "$b is an $ARCH executable" "$WANT_NATIVE" "$(elf_machine "$WORK/native/usr/local/bin/$b")"
  expect "$b is statically linked" static_elf "$WORK/native/usr/local/bin/$b"
done

step "3b. The image's own programs, run standalone (no recorder, no network)"
out=$(docker run --rm --entrypoint /usr/local/bin/camera-server "$IMAGE" healthcheck -url http://127.0.0.1:9/ 2>&1)
rc=$?
expect_eq "healthcheck without a viewer exits 1" 1 "$rc"
expect_re "healthcheck says why" '^unhealthy: ' "$out"
out=$(docker run --rm -i --entrypoint /usr/local/bin/dmss-bridge "$IMAGE" </dev/null 2>&1)
rc=$?
expect_eq "the bridge refuses empty input with status 78" 78 "$rc"
out=$(printf '{"serial":"","username":"","password":"","cloud_username":"","cloud_user_key":""}' | docker run --rm -i --entrypoint /usr/local/bin/dmss-bridge "$IMAGE" 2>&1)
rc=$?
expect_eq "the bridge refuses the empty template with status 78" 78 "$rc"
expect_re "and says what is missing" 'valid serial, username and password required' "$out"
out=$(docker run --rm -i --entrypoint /usr/local/bin/dmss-bridge "$IMAGE" somearg </dev/null 2>&1)
rc=$?
expect_eq "the bridge refuses command-line arguments with status 78" 78 "$rc"

# ---------------------------------------------------------------------------
step "4. Cross-architecture build: linux/$OTHER on this $ARCH runner"
cross_build() { docker buildx build --platform "linux/$OTHER" --output "type=local,dest=$WORK/cross" . >"$WORK/cross.log" 2>&1; }
if ! cross_build; then
  note "the default builder could not export the files; retrying with a docker-container builder. First attempt:"
  indent "$(tail -n 8 "$WORK/cross.log")" 8
  docker buildx create --name ci-builder --driver docker-container --use >/dev/null 2>&1
  rm -rf "$WORK/cross"
fi
if [ -d "$WORK/cross" ] || cross_build; then
  ok "buildx build for linux/$OTHER"
  for b in camera-server camera-web dmss-bridge; do
    expect_eq "$b (linux/$OTHER) is an $OTHER executable" "$WANT_OTHER" "$(elf_machine "$WORK/cross/usr/local/bin/$b")"
    expect "$b (linux/$OTHER) is statically linked" static_elf "$WORK/cross/usr/local/bin/$b"
  done
else
  bad "buildx build for linux/$OTHER"
  tail -n 25 "$WORK/cross.log"
fi

# ---------------------------------------------------------------------------
step "5. First run without the private files"
mv private private.away
dc up -d >"$WORK/missing.log" 2>&1
rc=$?
note "docker compose up -d exit status: $rc; output:"
indent "$(cat "$WORK/missing.log")" 20
if [ "$rc" -ne 0 ]; then ok "docker compose up refuses to start"; else bad "docker compose up refuses to start"; fi
expect_re "the error names the missing private files" 'private/(bridge|viewer)\.json|bridge_config|viewer_config' "$(cat "$WORK/missing.log")"
refuse "docker did not create a stray private/ directory" test -e private
expect_eq "no container is running" "" "$(docker ps -q --filter label=com.docker.compose.project=dmss-camera-server)"
reset_stack
mv private.away private

# ---------------------------------------------------------------------------
step "6a. Foreground 'docker compose up' with the unedited bridge template; Ctrl-C stops it"
write_viewer
use_template
chmod 644 private/*.json
setsid docker compose up >"$WORK/fg.log" 2>&1 &
UP_PID=$!
note "docker compose up runs as pid $UP_PID in process group $(group_of "$UP_PID")"
wait_for 60 "halts with status 78 (the real bridge rejects the empty template)" \
  grep -Eq 'supervisor: HALTED: the bridge exited with status 78 \(invalid private configuration\)' "$WORK/fg.log"
fg=$(cat "$WORK/fg.log")
expect_re "the bridge says what is wrong" 'valid serial, username and password required' "$fg"
expect_re "the supervisor says why it does not restart" 'Not restarting automatically' "$fg"
expect_re "the LAN notice is logged inside the container (expected, documented)" 'LAN viewing is enabled without a login' "$fg"
sleep 6
expect_eq "the container stays up but idle and is not restarting" "running 0" "$(inspect '{{.State.Status}} {{.RestartCount}}')"
refuse "the health probe fails while halted" probe
expect_re "and says why" '^unhealthy: ' "$(probe 2>&1)"
stop_up INT
if [ "$UP_ENDED" = yes ]; then ok "docker compose up ended after Ctrl-C (SIGINT to its process group, as a terminal sends it)"; else bad "docker compose up ended after Ctrl-C"; fi
note "docker compose up exit status after Ctrl-C: ${UP_STATUS:-unknown}; last output:"
indent "$(tail -n 8 "$WORK/fg.log")" 8
expect_eq "the container exited cleanly with status 0" "exited 0" "$(inspect '{{.State.Status}} {{.State.ExitCode}}')"
expect_re "the supervisor logged a clean stop" 'supervisor: stopped' "$(logs)"
reset_stack

step "6b. Private files at 0600 with the default container user: refused with a clear message"
write_viewer
use_template
chmod 600 private/*.json
dc up -d >/dev/null 2>&1
wait_for 40 "halts because the container user cannot read the files" \
  log_has 'supervisor: HALTED: cannot read the viewer configuration: open /run/secrets/viewer_config: permission denied'
expect_re "the message points to the README section" 'see README, "File permissions"' "$(logs)"
expect_eq "the container stays up and is not restarting" "running 0" "$(inspect '{{.State.Status}} {{.RestartCount}}')"
reset_stack

step "6c. Private files at 0600, container run as the files' owner (CAMERA_UID and CAMERA_GID in .env)"
printf 'CAMERA_UID=%s\nCAMERA_GID=%s\n' "$(id -u)" "$(id -g)" >.env
dc up -d >/dev/null 2>&1
wait_for 40 "reads the files and reaches the bridge, which rejects the empty template" \
  log_has 'supervisor: HALTED: the bridge exited with status 78'
expect_eq "the container runs as the owner of the files" "$(id -u):$(id -g)" "$(inspect '{{.Config.User}}')"
rm -f .env
reset_stack

# ---------------------------------------------------------------------------
step "7. docker compose restart re-reads the private files (edit in place, then replace the file)"
write_viewer
use_template
chmod 644 private/*.json
dc up -d >/dev/null 2>&1
wait_for 40 "first start: the unedited template is refused (message A)" log_has 'valid serial, username and password required'
printf '{"serial":"CI0000000001","username":"%s","password":"%s"}\n' "$SYN_USER" "$SYN_PASS" >private/bridge.json
dc restart >/dev/null 2>&1
wait_for 40 "restart after editing the file in place: new content is used (message B)" \
  log_has 'cloud_username and cloud_user_key required'
replace_bridge 'not json'
dc restart >/dev/null 2>&1
wait_for 40 "restart after replacing the file with a new one: new content is used (message C)" \
  log_has 'private configuration must be one JSON object with known fields'
replace_bridge "$(printf '{"serial":"CI0000000001","username":"%s","password":"%s","cloud_username":"a<b","cloud_user_key":"k"}' "$SYN_USER" "$SYN_PASS")"
dc up -d --force-recreate >/dev/null 2>&1
wait_for 40 "up -d --force-recreate also picks the new file up (message D)" log_has 'invalid characters in a protocol identifier'
reset_stack

# ---------------------------------------------------------------------------
step "8. Healthy flow with the stand-in bridge: docker compose up --build -d, hardening, restart policy, shutdown"
write_viewer
write_bridge
chmod 644 private/*.json
dcf up --build -d >"$WORK/up.log" 2>&1
rc=$?
expect_eq "docker compose up --build -d succeeds" 0 "$rc"
[ "$rc" -eq 0 ] || cat "$WORK/up.log"
expect_eq "rebuilding with the private files present left every image layer unchanged" "$IMAGE_LAYERS" "$(docker image inspect -f '{{json .RootFS.Layers}}' "$IMAGE")"
c=$(cid)
wait_for 150 "Docker reports the container healthy" health_is healthy
logs >"$WORK/stack.log"

status=$(curl -fsS --max-time 5 http://127.0.0.1:8080/api/status)
note "status: $status"
expect_eq "the viewer lists four cameras" 4 "$(jq '.cameras | length' <<<"$status")"
expect_eq "all four have a capture time" 4 "$(jq '[.cameras[] | select(.capturedAt > "2000")] | length' <<<"$status")"
for n in 1 2 3 4; do
  want=$(sed -n "s/.*serving channel=$n jpeg=\([0-9]*\) .*/\1/p" "$WORK/stack.log" | head -n 1)
  ctype=$(curl -fsS --max-time 5 -o "$WORK/cam$n.jpg" -w '%{content_type}' "http://127.0.0.1:8080/camera/$n.jpg")
  expect_eq "camera $n is served as image/jpeg" image/jpeg "$ctype"
  expect_eq "camera $n: padding after the image is trimmed ($want bytes)" "$want" "$(wc -c <"$WORK/cam$n.jpg" | tr -d ' ')"
  expect_eq "camera $n: ends with the JPEG end marker" ffd9 "$(tail -c 2 "$WORK/cam$n.jpg" | od -An -tx1 | tr -d ' \n')"
done
expect "the dashboard page loads" curl -fsS --max-time 5 -o /dev/null http://127.0.0.1:8080/
expect_re "docker compose ps reports healthy" '\(healthy\)' "$(dcf ps)"
dcf ps
expect "the health probe passes inside the container" probe

echo "--- exposure"
expect_eq "only the viewer port is published, on loopback" '{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"8080"}]}' "$(inspect '{{json .NetworkSettings.Ports}}')"
refuse "the recorder forward (18080) is not reachable on loopback" curl -sS --max-time 3 -o /dev/null http://127.0.0.1:18080/
if [ -n "$LAN_IP" ]; then
  refuse "the recorder forward (18080) is not reachable on the runner's LAN address" curl -sS --max-time 3 -o /dev/null "http://$LAN_IP:18080/"
  refuse "the viewer is not reachable on the LAN address by default" curl -sS --max-time 3 -o /dev/null "http://$LAN_IP:8080/api/status"
fi
expect_no "no host listener on 18080" '(:|\])18080$' "$(ss -Hltn | awk '{print $4}')"

echo "--- hardening"
expect_eq "not privileged" false "$(inspect '{{.HostConfig.Privileged}}')"
expect_eq "read-only root filesystem" true "$(inspect '{{.HostConfig.ReadonlyRootfs}}')"
expect_eq "all capabilities dropped" '["ALL"]' "$(inspect '{{json .HostConfig.CapDrop}}')"
expect_re "no-new-privileges" 'no-new-privileges' "$(inspect '{{json .HostConfig.SecurityOpt}}')"
expect_eq "its own network, not the host's" dmss-camera-server_default "$(inspect '{{.HostConfig.NetworkMode}}')"
expect_eq "no host PID namespace" "" "$(inspect '{{.HostConfig.PidMode}}')"
expect_eq "runs as 65532:65532" "65532:65532" "$(inspect '{{.Config.User}}')"
expect_no "no Docker socket" 'docker\.sock' "$(docker inspect "$c")"
expect_eq "only the secrets, the stand-in and /tmp are mounted" "" \
  "$(inspect '{{range .Mounts}}{{.Destination}}{{"\n"}}{{end}}' | grep -Ev '^(/run/secrets/(bridge|viewer)_config|/usr/local/bin/fakebridge|/tmp|)$')"
expect_eq "the bridge secret is mounted read-only" false "$(inspect '{{range .Mounts}}{{if eq .Destination "/run/secrets/bridge_config"}}{{.RW}}{{end}}{{end}}')"
expect_eq "the viewer secret is mounted read-only" false "$(inspect '{{range .Mounts}}{{if eq .Destination "/run/secrets/viewer_config"}}{{.RW}}{{end}}{{end}}')"
procs=$(docker top "$c" -eo pid,uid,args | tail -n +2)
expect_eq "the container runs three processes (supervisor, viewer, bridge)" 3 "$(grep -c . <<<"$procs")"
expect_eq "every process runs as uid 65532" 65532 "$(awk '{print $2}' <<<"$procs" | sort -u)"
note "processes: $(awk '{$1 = ""; $2 = ""; sub(/^ +/, ""); print}' <<<"$procs" | tr '\n' ';')"

echo "--- the password does not leak"
absent "not in docker inspect" "$(docker inspect "$c")"
absent "not in the container logs" "$(cat "$WORK/stack.log")"
# docker top rejects a ps format without a pid column, so ask for one explicitly.
expect_re "docker top lists the viewer, so the next check is not vacuous" 'camera-web' "$(docker top "$c" -eo pid,args)"
absent "not in docker top" "$(docker top "$c" -eo pid,args)"
absent "not in docker compose config" "$(dcf config)"
if sudo -n true 2>/dev/null; then
  : >"$WORK/proc.txt"
  while read -r p _; do
    sudo -n cat "/proc/$p/environ" "/proc/$p/cmdline" 2>/dev/null </dev/null | tr '\0' '\n' >>"$WORK/proc.txt"
  done <<<"$procs"
  expect_re "the /proc files of the container's processes could be read" 'camera-web' "$(cat "$WORK/proc.txt")"
  absent "not in the environment or arguments of any process" "$(cat "$WORK/proc.txt")"
else
  note "sudo is unavailable: skipped the /proc check"
fi

echo "--- restart without re-entry"
dcf restart >/dev/null 2>&1
wait_for 90 "after docker compose restart, snapshots flow again" probe
# docker kill is a deliberate stop as far as restart policies go, so crash the
# supervisor from the host instead, as an out-of-memory kill would.
if sudo -n true 2>/dev/null; then
  before=$(inspect '{{.RestartCount}}')
  sudo kill -KILL "$(inspect '{{.State.Pid}}')"
  restarted() { [ "$(docker inspect -f '{{.RestartCount}}' "$c")" -gt "$before" ]; }
  wait_for 60 "after the supervisor is killed, the restart policy starts the container again" restarted
  wait_for 90 "and snapshots flow again without re-entering anything" probe
  wait_for 120 "Docker reports healthy again" health_is healthy
else
  note "sudo is unavailable: skipped the crash-restart check"
fi

echo "--- clean shutdown"
stamp=$(date -u +%Y-%m-%dT%H:%M:%SZ)
started=$SECONDS
dcf stop >/dev/null 2>&1
elapsed=$((SECONDS - started))
expect_eq "docker compose stop leaves exit status 0" "exited 0" "$(docker inspect -f '{{.State.Status}} {{.State.ExitCode}}' "$c")"
if [ "$elapsed" -le 12 ]; then ok "it stopped within the grace period (${elapsed} s)"; else bad "it stopped within the grace period (took ${elapsed} s)"; fi
after=$(docker logs --since "$stamp" "$c" 2>&1)
expect_re "the stand-in bridge was told to stop" 'fakebridge: .*stopping' "$after"
expect_re "the supervisor logged a clean stop" 'supervisor: stopped' "$after"
indent "$after" 10

echo "--- the private files survive down and up"
dcf down -v >/dev/null 2>&1
expect_eq "docker compose down removes the container" "" "$(docker ps -aq --filter label=com.docker.compose.project=dmss-camera-server)"
dcf up -d >/dev/null 2>&1
wait_for 90 "up again: snapshots flow without re-entering anything" probe

# ---------------------------------------------------------------------------
step "9. LAN viewing is an explicit opt-in (CAMERA_BIND in .env)"
if [ -n "$LAN_IP" ]; then
  reset_stack
  printf 'CAMERA_BIND=%s\n' "$LAN_IP" >.env
  dcf up -d >/dev/null 2>&1
  wait_for 90 "the viewer answers on $LAN_IP when .env says CAMERA_BIND=$LAN_IP" curl -fsS --max-time 3 "http://$LAN_IP:8080/api/status"
  expect_eq "published only on that address" "{\"8080/tcp\":[{\"HostIp\":\"$LAN_IP\",\"HostPort\":\"8080\"}]}" "$(inspect '{{json .NetworkSettings.Ports}}')"
  refuse "the recorder forward is still not reachable" curl -sS --max-time 3 -o /dev/null "http://$LAN_IP:18080/"
  refuse "loopback is not listening when a LAN address is chosen" curl -sS --max-time 3 -o /dev/null http://127.0.0.1:8080/api/status
  rm -f .env
else
  note "no LAN address found: skipped"
fi
reset_stack

# ---------------------------------------------------------------------------
step "9b. Another program already uses port 8080: the failure is clear and CAMERA_PORT is the way out"
python3 -m http.server 8080 --bind 127.0.0.1 --directory "$WORK" >/dev/null 2>&1 &
BUSY_PID=$!
wait_for 10 "another program is listening on 127.0.0.1:8080" curl -sS --max-time 2 -o /dev/null http://127.0.0.1:8080/
timeout 180 docker compose -f compose.yaml -f ci/compose.fake.yaml up -d >"$WORK/busy.log" 2>&1
rc=$?
note "docker compose up -d exit status: $rc; output:"
indent "$(cat "$WORK/busy.log")" 12
if [ "$rc" -ne 0 ]; then ok "docker compose up fails while the port is taken"; else bad "docker compose up fails while the port is taken"; fi
expect_re "the error says the address is already in use" 'already (in use|allocated)' "$(cat "$WORK/busy.log")"
expect "the other program is undisturbed" curl -sS --max-time 2 -o /dev/null http://127.0.0.1:8080/
reset_stack
printf 'CAMERA_PORT=8081\n' >.env
dcf up -d >/dev/null 2>&1
wait_for 90 "with CAMERA_PORT=8081 in .env the viewer answers on 8081" curl -fsS --max-time 3 http://127.0.0.1:8081/api/status
expect_eq "published on that port, on loopback only" '{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"8081"}]}' "$(inspect '{{json .NetworkSettings.Ports}}')"
rm -f .env
kill "$BUSY_PID" 2>/dev/null
wait "$BUSY_PID" 2>/dev/null
BUSY_PID=
reset_stack

# ---------------------------------------------------------------------------
step "10. Nothing private ended up in the image, which was rebuilt while private files existed"
c=$(docker create "$IMAGE")
docker export "$c" >"$WORK/final-fs.tar"
docker rm "$c" >/dev/null
expect_no "no private files in the image" '(^|/)(private|\.env|bridge\.json|viewer\.json)(/|$)' "$(tar -tf "$WORK/final-fs.tar")"
# The control proves that grep can see inside the tar, so a miss below means something.
if ! grep -aFq -- "usr/local/bin/camera-web" "$WORK/final-fs.tar"; then bad "the image archive could be searched (control)"; elif grep -aFq -- "$SYN_PASS" "$WORK/final-fs.tar"; then bad "the synthetic password is not in any file of the image"; else ok "the synthetic password is not in any file of the image"; fi

# ---------------------------------------------------------------------------
step "Summary"
echo "$PASSES checks passed, ${#FAILURES[@]} failed"
for f in "${FAILURES[@]}"; do echo "  FAILED: $f"; done
if [ "${#FAILURES[@]}" -gt 0 ]; then
  echo "--- diagnostics"
  docker ps -a
  ss -ltn
  if [ -n "$(cid)" ]; then logs | tail -n 60; fi
fi
[ "${#FAILURES[@]}" -eq 0 ]
