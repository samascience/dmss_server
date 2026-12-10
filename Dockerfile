# DMSS camera server image: the authenticated recorder bridge, the four-camera
# viewer, and a small supervisor that runs both. See README.md, "Run with Docker".
#
# No credential, QR payload or device identifier is ever copied into this image:
# the private runtime files are mounted by Compose at /run/secrets at run time
# (see compose.yaml), and .dockerignore keeps them out of the build context.

# The build runs natively on the build machine and cross-compiles, so a
# multi-platform build does not need emulation. Base images are pinned by digest.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.25@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS build

ARG TARGETOS
ARG TARGETARCH

ENV CGO_ENABLED=0 \
    GOTOOLCHAIN=local \
    GOFLAGS=-buildvcs=false

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download && go mod verify

COPY . .

RUN set -eu; \
    export GOOS="${TARGETOS:-linux}" GOARCH="${TARGETARCH:-}"; \
    go build -trimpath -ldflags="-s -w -buildid=" -o /out/bin/dmss-bridge .; \
    go build -trimpath -ldflags="-s -w -buildid=" -o /out/bin/camera-web ./cmd/camera-web; \
    go build -trimpath -ldflags="-s -w -buildid=" -o /out/bin/camera-server ./cmd/camera-server

# The binaries embed code from the module graph, so ship every dependency's
# licence text (MIT/BSD require the notice to travel with binaries).
RUN set -eu; \
    go list -deps -f '{{with .Module}}{{.Path}} {{.Dir}}{{end}}' . ./cmd/... > /tmp/modules; \
    sort -u /tmp/modules > /tmp/modules.sorted; \
    while read -r path dir; do \
      [ -n "$dir" ] || continue; \
      for file in "$dir"/LICENSE* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do \
        if [ -f "$file" ]; then \
          mkdir -p "/out/licenses/$path"; \
          cp "$file" "/out/licenses/$path/"; \
        fi; \
      done; \
    done < /tmp/modules.sorted

# Static binaries only: no shell, no package manager, no root.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

LABEL org.opencontainers.image.title="dmss-camera-server" \
      org.opencontainers.image.description="Authenticated DMSS recorder bridge and four-camera snapshot viewer" \
      org.opencontainers.image.source="https://github.com/samascience/dmss_server" \
      org.opencontainers.image.licenses="MIT"

COPY --from=build /out/bin/ /usr/local/bin/
COPY --from=build /out/licenses/ /usr/share/doc/dmss-camera-server/licenses/
COPY LICENSE /usr/share/doc/dmss-camera-server/LICENSE

USER 65532:65532

# The viewer. The recorder forward (18080) stays inside the container.
EXPOSE 8080

# Healthy while the viewer holds a snapshot newer than 90 seconds: it turns
# unhealthy if the recorder is unreachable or the supervisor has halted.
HEALTHCHECK --interval=30s --timeout=6s --start-period=60s --retries=3 \
    CMD ["/usr/local/bin/camera-server", "healthcheck"]

ENTRYPOINT ["/usr/local/bin/camera-server"]
