# Backward-compatible alias — builds erebrus-node (also installs `erebrus` symlink binary).
# syntax=docker/dockerfile:1
# Builds natively on the build host and cross-compiles for TARGETARCH, so
# multi-arch images need no emulation. The binary is pure Go.
FROM --platform=$BUILDPLATFORM golang:1.26.12-alpine3.23 AS build-app
WORKDIR /app
COPY go.mod go.sum ./
COPY third_party/sing-vmess/go.mod ./third_party/sing-vmess/
RUN go mod download
COPY . .
# .git is not in the build context (.dockerignore); CI passes the version.
ARG VERSION=2.0.0-dev
ARG TARGETOS=linux
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -tags "with_utls" \
    -ldflags "-X github.com/NetSepio/erebrus/internal/config.Version=${VERSION}" \
    -o erebrus-node ./cmd/erebrus-node && \
    ln -sf erebrus-node erebrus

FROM alpine:3.23.5
WORKDIR /app
RUN apk update && apk add --no-cache bash wireguard-tools iptables ip6tables bind-tools ca-certificates
COPY --from=build-app /app/erebrus-node .
COPY --from=build-app /app/erebrus .
RUN chmod +x ./erebrus-node ./erebrus

EXPOSE 9080/tcp
EXPOSE 51820/udp
EXPOSE 443/tcp
EXPOSE 443/udp
# libp2p (9002/tcp) is off unless P2P_ENABLED=true; publish it yourself then.

VOLUME ["/var/lib/erebrus", "/etc/wireguard"]

ENTRYPOINT ["/app/erebrus-node"]
