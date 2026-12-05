# syntax=docker/dockerfile:1
#
# Reya Browser in a container: the reya-browser binary, Debian's Chromium (amd64 and arm64),
# Xvfb for headed sessions, fonts, tini, and an unprivileged user. Nothing secret is built in:
# tokens are made at first start inside the data volume, and the vault key comes from a
# mounted file at run time. See "Docker" in README.md for how to run it.
#
#   docker build -t reya-browser .
#   docker buildx build --platform linux/amd64,linux/arm64 -t reya-browser .

# Matches the go directive in go.mod; GOTOOLCHAIN=local makes a mismatch fail instead of
# downloading another toolchain during the build.
ARG GO_VERSION=1.26.2
ARG DEBIAN_RELEASE=trixie

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-${DEBIAN_RELEASE} AS build
WORKDIR /src
ENV GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS TARGETARCH
# Version stamps only; never pass a secret as a build argument (it is kept in the image history).
ARG VERSION=dev COMMIT=none DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
      -o /out/reya-browser ./cmd/reya-browser

FROM debian:${DEBIAN_RELEASE}-slim

# chromium: Debian's build exists for amd64 and arm64 alike (Google Chrome and Chrome for
# Testing have no Linux arm64 build). xvfb: headed sessions get a virtual display, which the
# service starts and stops itself. Fonts: Latin, symbols, CJK and colour emoji, so pages
# render (and measure) like a desktop's.
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates chromium tini xvfb xauth \
      fonts-liberation fonts-dejavu-core fonts-noto-core fonts-noto-cjk fonts-noto-color-emoji \
 && rm -rf /var/lib/apt/lists/*

# The service runs as an unprivileged user: Chrome keeps its sandbox only when not root.
# /data is the data home (config.toml, tokens, vault, profiles, logs; 0700). /agent-token is
# where the opt-in network setup keeps the agent token for agents in other containers.
ARG UID=10001
RUN groupadd --system --gid ${UID} rb \
 && useradd --system --uid ${UID} --gid rb --home-dir /home/rb --create-home --shell /usr/sbin/nologin rb \
 && install -d -m 0700 -o rb -g rb /data /agent-token \
 && install -d -m 1777 /tmp/.X11-unix

COPY --from=build /out/reya-browser /usr/local/bin/reya-browser
COPY --chmod=0755 docker/entrypoint.sh /usr/local/bin/reya-entrypoint
COPY LICENSE /usr/share/doc/reya-browser/LICENSE

ENV REYA_BROWSER_HOME=/data
USER rb
WORKDIR /home/rb
VOLUME ["/data"]

# The API listens on 127.0.0.1:9333 inside the container (and on the Unix socket in
# /data/run). It is not reachable from outside unless the network opt-in is configured.
EXPOSE 9333

HEALTHCHECK --interval=30s --timeout=10s --start-period=30s --retries=3 \
  CMD ["reya-browser", "status"]

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/reya-entrypoint"]
CMD ["reya-browser", "daemon"]
