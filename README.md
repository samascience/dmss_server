# DMSS camera server

An authenticated bridge to a DMSS-compatible recorder plus a four-camera snapshot viewer, packaged as one Docker container.

```sh
mkdir -m 700 private
cp examples/bridge.example.json private/bridge.json
cp examples/viewer.example.json private/viewer.json
# edit both files (see "Private configuration"), then:
chmod 644 private/*.json
docker compose up --build
```

Then open <http://127.0.0.1:8080>. The details are below.

There is **no QR importer and no web setup**: you supply the recorder's serial, login and a cloud application identity as private JSON files. A recorder QR or a DMSS export card alone is not enough to start the bridge.

## Run with Docker

You need Docker Engine or Docker Desktop with the Compose plugin (`docker compose version`) and network access for the first build.

1. **Create the private files.** They live in `private/`, which is excluded from Git (`.gitignore`) and from the image (`.dockerignore`):

   ```sh
   mkdir -m 700 private
   cp examples/bridge.example.json private/bridge.json
   cp examples/viewer.example.json private/viewer.json
   ```

2. **Fill them in** with a local editor, not with shell commands that end up in your history (see "Private configuration"). An unedited template is refused at start-up. Never upload these files to GitHub or paste them into chat.

3. **Set permissions** so the container user can read them (see "File permissions"):

   ```sh
   chmod 644 private/*.json
   ```

4. **Build and start:**

   ```sh
   docker compose up --build        # foreground; Ctrl-C stops it
   docker compose up --build -d     # or in the background
   ```

5. **Open <http://127.0.0.1:8080>.** The page loads at once; images appear when the bridge has connected and the recorder has answered. `docker compose ps` shows `healthy` once a recent snapshot has arrived. Follow progress with `docker compose logs -f`.

The private files stay on your computer, so the container can be stopped, restarted or rebuilt without entering anything again. After editing or replacing a file, run `docker compose restart`; on Linux it re-reads the files. If your Docker setup keeps serving the old content, use `docker compose up -d --force-recreate`. Stop with `docker compose stop`; `docker compose down` removes the container.

Optional settings go in a git-ignored `.env` file next to `compose.yaml`, or in the shell:

| Variable | Default | Meaning |
| --- | --- | --- |
| `CAMERA_BIND` | `127.0.0.1` | Address the viewer port is published on. See "Viewing from other computers". |
| `CAMERA_PORT` | `8080` | Published port. Change it if another program already uses 8080. |
| `CAMERA_UID`, `CAMERA_GID` | `65532` | User the container runs as. See "File permissions". |

### If the first start fails

- **`invalid mount config for type "bind": bind source path does not exist: …/private/bridge.json`** (or `viewer.json`): a private file is missing. Nothing was started and Docker does not create the file for you. Repeat steps 1 and 2.
- **`… failed to bind host port for 127.0.0.1:8080:…: address already in use`**: another program on this computer already uses port 8080. Put `CAMERA_PORT=8081` in `.env`, run `docker compose up -d` again and open <http://127.0.0.1:8081>. This is the wording of Docker Engine 28; other versions may say `port is already allocated`.
- **`permission denied`** or **`HALTED: …`** in the logs, or an `unhealthy` container: see "File permissions" and "What the container does".

## Private configuration

Each program reads a single JSON object. Fields not listed here are refused by the bridge. Every value is a string.

| File | Required fields | Purpose |
| --- | --- | --- |
| `private/bridge.json` | `serial`, `username`, `password`, `cloud_username`, `cloud_user_key` | The recorder's serial and login, plus a separately authorized SmartPSS-compatible application identity. |
| `private/viewer.json` | `username`, `password` | A recorder account that may view snapshots. It can differ from the bridge login. The viewer does not need the cloud values. |

- `serial` may contain letters, digits, `_` and `-` (up to 128 characters).
- `username`, `cloud_username` and `randsalt` must not contain `"`, `\`, `<`, `>`, `&` or control characters.
- `randsalt` is optional if the recorder uses the default salt. If it requires a nondefault salt, supply its authorized value, or provide `device_info_key` and `device_info_iv` together for encrypted device information (32 and 16 bytes, as strings).
- No application keys or device-information decryption material are bundled. Provisioning these through third parties for this cloud endpoint has **not** been verified; do not assume DoLynk OpenAPI keys are compatible.

## File permissions

Compose mounts each private file read-only at `/run/secrets/` **with the permissions it has on your disk**, and the container runs as an unprivileged user (UID and GID 65532 by default). That user must be able to read the files, or the container stops with `cannot read the … configuration: … permission denied`.

- **Default:** keep the `private/` directory at `0700` (`mkdir -m 700`) and the files at `0644`. Other users of the computer cannot enter the directory, so they cannot read the files.
- **Stricter, Linux:** run the container as yourself so the files can be `0600`. Put your own IDs in `.env` (`id -u`, `id -g`) and then `chmod 600 private/*.json`:

  ```sh
  CAMERA_UID=1000
  CAMERA_GID=1000
  ```

Rootless Docker and Podman remap user IDs; use the default setup there. Docker Desktop for macOS and Windows has not been tested.

## Viewing from other computers

**The viewer has no login, by design (trusted-LAN viewing).** Anyone who can reach its port sees all four cameras and can change the shared capture interval (1-5 seconds, default 5). It holds the recorder login itself and never asks visitors for it. More viewers do not cause extra recorder captures.

- By default Compose publishes the port on `127.0.0.1` only: just this computer.
- To allow a trusted LAN, set `CAMERA_BIND` to this computer's LAN address in `.env`, for example `CAMERA_BIND=192.168.1.50`, then `docker compose up -d`. Prefer a specific address over `0.0.0.0`.
- Docker-published ports can bypass host firewalls such as `ufw` on Linux: check what the port is reachable from.
- Never forward the port from your router or expose it to the internet. For remote access use a VPN or a reverse proxy that adds authentication; neither is included.
- The recorder forward (port 18080) is never published. It exists only inside the container.
- The viewer logs `LAN viewing is enabled without a login. Do not expose this port to the internet.` whenever it listens on a non-loopback address. Inside a container it always does, so the line is expected; `CAMERA_BIND` decides who can really reach it.

## What the container does

`camera-server` is the container's main process. It starts the viewer, waits until it answers, then starts the bridge. Each program receives its private file on standard input, never as an argument or environment variable.

| Situation | Response |
| --- | --- |
| A private file is missing, empty or unreadable | Logs the reason and halts. |
| The viewer exits or does not answer within 20 seconds of starting | Halts. |
| The bridge reports rejected credentials (status 77) or invalid configuration (78) | Halts. |
| The recorder is offline or not found (69), or the bridge cannot connect (75) | Retries forever, waiting 5 seconds, doubling up to 5 minutes. |
| The bridge exits any other way | Retries, but halts after 5 unexpected exits in a row. A run of a minute or more starts the count over. |
| The viewer crashes after it was ready | Restarts alone; the bridge keeps running and cached images stay. |
| `docker compose stop` or SIGTERM | Stops both programs and exits. |

**Halting** stops both programs and logs `HALTED: <reason>`. The container then stays up but idle instead of exiting. That is deliberate: with `restart: unless-stopped`, an exit would make Docker retry the same rejected login in a loop, which can lock the recorder account. Fix the private files, then run `docker compose restart`.

**Health:** the container is healthy while the viewer holds a snapshot newer than 90 seconds. It becomes unhealthy if the recorder is unreachable or the container has halted. Docker only reports this; it does not restart anything because of it.

## Security notes

- Unprivileged and locked down: non-root user, read-only root filesystem, all capabilities dropped, `no-new-privileges`, no Docker socket, no privileged mode, no host networking.
- The image holds no credentials. The private files are Compose secrets mounted at run time, and `.dockerignore` keeps `private/` and `.env` out of the build context.
- The recorder is reached only through the bridge's loopback forward inside the container, and only its HTTP service is forwarded.
- Credentials are not passed as arguments or environment variables, and the programs are written not to print them. Still read logs before sharing them.

## Run without Docker

With Go 1.25 or newer:

```sh
go build -trimpath -o bin/dmss-bridge .
go build -trimpath -o bin/camera-web ./cmd/camera-web
go build -trimpath -o bin/camera-server ./cmd/camera-server
go test ./...
```

Run both programs under the same supervisor the container uses, with the private files kept outside the checkout (directory `0700`, files `0600`):

```sh
./bin/camera-server -listen 127.0.0.1:8080 \
  -viewer ./bin/camera-web -bridge ./bin/dmss-bridge \
  -viewer-config "$HOME/.config/dmss/viewer.json" \
  -bridge-config "$HOME/.config/dmss/bridge.json"
```

Or run them separately, each reading its JSON from standard input:

```sh
./bin/dmss-bridge < "$HOME/.config/dmss/bridge.json"     # forwards the recorder's HTTP service to 127.0.0.1:18080
./bin/camera-web  < "$HOME/.config/dmss/viewer.json"     # viewer on http://127.0.0.1:8080
```

The bridge uses the SmartPSS profile, device Type 1 authentication and no port pooling. It has no Type 0 fallback, takes no secrets on the command line and does not run the upstream self-updater. The viewer authenticates to the recorder with HTTP Basic or Digest, caches the latest JPEG of channels 1-4, marks stale images with their capture time and stretches each whole image to 16:9 without cropping. To share it on a trusted LAN, pass `-listen <host-LAN-IP>:8080`; the exposure warnings above apply.

## Checking the Docker setup

`ci/validate.sh` builds the image and exercises the Compose flow with real Docker, using generated synthetic credentials and a stand-in for the bridge (`ci/fakebridge`), so it needs no recorder and no vendor cloud. It is meant for a disposable Ubuntu or Debian machine with Docker (Engine, Compose and Buildx), `curl`, `jq` and Python 3. It creates and deletes `private/` and `.env` in the checkout, removes the containers of the Compose project `dmss-camera-server`, uses ports 8080, 8081 and 18080, and refuses to run unless `DMSS_CI_VALIDATE=yes` is set, or when `private/`, `.env` or containers of that project already exist. Do not run it on a machine that hosts your real stack.

The `docker-validation` workflow runs it on GitHub-hosted amd64 and arm64 runners. It starts only by hand: from the repository's Actions tab, or with `gh workflow run docker-validation.yml`.

## Limitations

- No QR importer or web setup; the recorder serial, login and cloud application identity must be supplied as private JSON. Legitimate provisioning of the cloud application identity is not verified.
- Tested with synthetic fixtures and stand-ins only. Unit tests cover the bridge's exit statuses and the supervisor's start, restart, halt and shutdown behaviour. The real viewer and supervisor binaries also ran together against a fake recorder (snapshots with trailing padding, a rejected login, an offline recorder, an empty configuration template, a missing file).
- The image and Compose file were built and run with real Docker on GitHub-hosted Ubuntu 24.04 runners (linux/amd64 and linux/arm64; Docker Engine 28.0.4, Compose 2.38.2) using synthetic credentials: 129 checks passed on each. They covered the build, the hardening settings, which ports are reachable, the missing-file and busy-port errors, restart and shutdown, and that the test password appears nowhere in the image, logs, `docker inspect`, `docker top` or any process's arguments or environment. The healthy path used a stand-in for the bridge, because the real one needs a recorder and the vendor cloud; the real bridge ran only with invalid configurations (empty, the unedited template, missing fields, malformed JSON), which it rejects before any network access. The checks are in `ci/` (see [Checking the Docker setup](#checking-the-docker-setup)). Nothing has been run against a real recorder or the vendor cloud, and Docker Desktop for macOS and Windows was not tested.
- `go test ./...` passes and `go test -race ./cmd/...` is clean, but `go test -race ./core/` reports data races in the imported test `TestHandshakeLocalChannelPromptAndSnapshotted`. They are in the source as imported (checked at the import commit) and were not changed here. The test restores package-level timeouts and calls `Tunnel.reset()` while a background step is still running; whether the same overlap can occur in production was not analysed.
- Peer-to-peer connectivity through Docker's network address translation has not been verified.
- No image is published; build it locally.

## Source

The bridge is derived from [undervolter/dh-fwd](https://github.com/undervolter/dh-fwd) at `90832e766d9ad4f016c3b31feb2941d7ca8ac276`, with subsequent transport fixes, the snapshot viewer, the supervisor and private configuration changes. Distributed under the [MIT License](LICENSE), copyright (c) 2026 undervolter. The image also carries the licence texts of the Go modules it is built from. Regression tests use synthetic credentials, not vendor application identities.
