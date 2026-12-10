# DMSS camera bridge and viewer

This is a **Go source release**, not a Docker appliance. It contains an authenticated recorder HTTP bridge and a four-channel snapshot viewer. There is no Compose file, QR importer, or web setup. A recorder QR or DMSS export card alone is not enough to start the bridge.

## Build

With Go 1.25 or newer:

```sh
go build -trimpath -o bin/dmss-bridge .
go build -trimpath -o bin/camera-web ./cmd/camera-web
go test ./...
```

## Run locally

1. Prepare private JSON files **outside the checkout**, readable only by the operator (directory mode `0700`, files `0600`). Populate them in a local editor or secret manager, not in shell history. Never upload them to GitHub. Both programs read a single JSON object from standard input.

   | File | Required string fields | Purpose |
   | --- | --- | --- |
   | `bridge.json` | `serial`, `username`, `password`, `cloud_username`, `cloud_user_key` | Recorder serial and login plus a separately authorized SmartPSS-compatible application identity. |
   | `viewer.json` | `username`, `password` | Recorder account with permission to view snapshots. The viewer does not need the cloud credentials. |

   `randsalt` is optional if the recorder uses the default salt. If the recorder requires a nondefault salt, supply its authorized value or provide `device_info_key` and `device_info_iv` together for encrypted device information (32 and 16 bytes respectively, as strings). No application keys or device-info decryption material are bundled. Third-party provisioning for this cloud endpoint has **not** been verified; do not assume DoLynk OpenAPI keys are compatible.

2. Start the bridge and leave it running:

   ```sh
   ./bin/dmss-bridge < "$HOME/.config/dmss/bridge.json"
   ```

   This entry point uses the SmartPSS profile, device **Type 1 authentication** and no port pooling. It does not offer a Type 0 fallback, accept secrets on the command line, or run the upstream self-updater. Only the recorder's HTTP service is forwarded, on `127.0.0.1:18080`. Startup failures exit; established connections retry after a transport loss. Authentication rejection stops the bridge.

3. In a second terminal, start the viewer and open <http://127.0.0.1:8080>:

   ```sh
   ./bin/camera-web < "$HOME/.config/dmss/viewer.json"
   ```

   The viewer authenticates to the recorder through the loopback forward using HTTP Basic or Digest. It caches the latest JPEG for each of channels 1-4, marks stale images with their capture time and stretches the whole image to 16:9 without cropping. The shared capture interval is 1-5 seconds, default 5. More viewers do not trigger extra recorder captures.

**LAN exposure:** By default both listeners are loopback-only. For anonymous **trusted-LAN** viewing, pass `-listen <host-LAN-IP>:8080` to `camera-web` only. Everyone who can reach that port can see the cameras and change the capture interval. Do not expose it to the internet or publish the recorder forward. Stop either process with Ctrl-C.

## Source

The bridge is derived from [undervolter/dh-fwd](https://github.com/undervolter/dh-fwd) at `90832e766d9ad4f016c3b31feb2941d7ca8ac276`, with subsequent transport fixes, the snapshot viewer, and private configuration changes. Distributed under the [MIT License](LICENSE), copyright (c) 2026 undervolter. Regression tests use synthetic credentials, not vendor application identities.
