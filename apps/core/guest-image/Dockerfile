# Sous helper image: the Linux environment each helper task runs in.
# Built by build.sh into an OCI archive; the runner loads it by manifest digest.
FROM debian:bookworm-slim

ARG NODE_VERSION=22.12.0
ARG TARGETARCH

ENV DEBIAN_FRONTEND=noninteractive LANG=C.UTF-8 LC_ALL=C.UTF-8

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates curl git openssh-client xz-utils unzip \
      python3 python3-pip python3-venv \
      build-essential pkg-config \
      ripgrep jq less procps \
 && rm -rf /var/lib/apt/lists/*

RUN set -eu; \
    case "${TARGETARCH:-arm64}" in arm64) arch=arm64;; amd64) arch=x64;; *) echo "unsupported arch" >&2; exit 1;; esac; \
    curl -fsSL "https://nodejs.org/dist/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-${arch}.tar.xz" -o /tmp/node.tar.xz; \
    curl -fsSL "https://nodejs.org/dist/v${NODE_VERSION}/SHASUMS256.txt" -o /tmp/SHASUMS256.txt; \
    (cd /tmp && grep " node-v${NODE_VERSION}-linux-${arch}.tar.xz\$" SHASUMS256.txt | sed "s#node-v${NODE_VERSION}-linux-${arch}.tar.xz#node.tar.xz#" | sha256sum -c -); \
    tar -xJf /tmp/node.tar.xz -C /usr/local --strip-components=1 --no-same-owner; \
    rm -f /tmp/node.tar.xz /tmp/SHASUMS256.txt; \
    node --version

# Go for acceptance commands like `go test ./...`; pinned to the go.dev SHA-256.
ARG GO_VERSION=1.27.4
RUN set -eu; \
    case "${TARGETARCH:-arm64}" in \
      arm64) sum=3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92;; \
      amd64) sum=7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840;; \
      *) echo "unsupported arch" >&2; exit 1;; esac; \
    curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${TARGETARCH:-arm64}.tar.gz" -o /tmp/go.tar.gz; \
    echo "${sum}  /tmp/go.tar.gz" | sha256sum -c -; \
    tar -xzf /tmp/go.tar.gz -C /usr/local --no-same-owner; \
    rm -f /tmp/go.tar.gz; \
    ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/; \
    go version

# build.sh generates this recipe from the workstation's pinned installer.
RUN --mount=type=bind,source=install-codex.sh,target=/tmp/install-codex.sh \
    sh /tmp/install-codex.sh

# The helper runs as an unprivileged user with a writable home.
RUN useradd --create-home --uid 1000 --shell /bin/bash helper \
 && mkdir -p /workspace && chown helper:helper /workspace \
 && git config --system user.name "Sous helper" \
 && git config --system user.email "helper@sous.local" \
 && git config --system init.defaultBranch main \
 && git config --system safe.directory '*'

WORKDIR /workspace
