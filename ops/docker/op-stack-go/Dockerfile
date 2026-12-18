# automatically set by buildkit, can be changed with --platform flag
# see https://docs.docker.com/engine/reference/builder/#automatic-platform-args-in-the-global-scope
# TARGETOS
# TARGETARCH
# TARGETPLATFORM
# BUILDPLATFORM

# All target images use this as base image, and add the final build results.
# It will default to the target platform.
# celo: alpine instead of upstream's chainguard/static — Celo's Helm charts and the
# node docker-compose start these images through /bin/sh scripts (sed, cat, nc).
ARG TARGET_BASE_IMAGE=alpine:3.23@sha256:85fe1e81d6758c208f3e1eed4338a1997e19d4be002d4dd32d3100c9a8c010a0

# op-challenger runs on Wolfi: glibc for kona-host, busybox for the chart's
# /bin/sh entrypoint, plus a bundled musl loader for the musl-linked cannon embeds.
ARG CHALLENGER_TARGET_BASE_IMAGE=chainguard/wolfi-base:latest@sha256:02dab76bd852a70556b5b2002195c8a5fdab77d323c433bf6642aab080489795

# Base for the Espresso Nitro enclave targets.
ARG ENCLAVE_BASE_IMAGE=alpine:3.22

# builder_foundry does not need to be built on $BUILDPLATFORM, as foundry produces static binaries.
FROM alpine:3.21 AS builder_foundry

# Build args are only-available in top-level by default, so we'll need to declare it inside the stage too
ARG TARGETARCH

# apk has no built-in download retry; loop so a transient CDN drop doesn't flake CI (~5 min budget).
RUN n=0; until apk add --no-cache curl bash git jq; do n=$((n+1)); [ "$n" -ge 15 ] && exit 1; echo "apk add retry $n/15 in 20s" >&2; sleep 20; done

COPY ./op-deployer/pkg/deployer/forge/version.json /tmp/op-deployer-versions.json

# Verify forge checksums
RUN <<-EOF
    #!/bin/bash
    set -e

    FOUNDRY_VERSION="$(jq -r '.forge' /tmp/op-deployer-versions.json)"
    FOUNDRY_PLATFORM=alpine_${TARGETARCH}
    FOUNDRY_URL="https://github.com/foundry-rs/foundry/releases/download/${FOUNDRY_VERSION}/foundry_${FOUNDRY_VERSION}_${FOUNDRY_PLATFORM}.tar.gz"
    DOWNLOAD_PATH="/tmp/forge.tar.gz"

    # Download the artifact archive
    curl -fL --retry 5 --retry-all-errors --retry-delay 2 -o ${DOWNLOAD_PATH} "${FOUNDRY_URL}"

    # Ensure the checksum matches our expectations
    ACTUAL_SHA="$(sha256sum "${DOWNLOAD_PATH}" | awk '{print $1}')"
    EXPECTED_SHA="$(jq -r --arg arch "${FOUNDRY_PLATFORM}" '.checksums[$arch]' /tmp/op-deployer-versions.json)"

    [ "${ACTUAL_SHA}" == "${EXPECTED_SHA}" ] || (echo "Forge checksum mismatch: Expected $EXPECTED_SHA, got $ACTUAL_SHA" && exit 1)

    # Extract the archive. op-deployer runs forge, and anvil for `op-deployer prepare` and `continue`.
    tar -xzf "${DOWNLOAD_PATH}" -C /usr/local/bin forge anvil
EOF

# Display installed version for visibility
RUN forge --version && anvil --version

# We may be cross-building for another platform. Specify which platform we need as builder.
FROM --platform=$BUILDPLATFORM golang:1.26.11-alpine3.23 AS builder

# Enforce that builds use the committed go.mod/go.sum exactly and never
# silently mutate them. Fails the build if the lockfile is out of date.
ENV GOFLAGS=-mod=readonly

# apk has no built-in download retry; loop so a transient CDN drop doesn't flake CI (~5 min budget).
RUN n=0; until apk add --no-cache curl tar gzip make gcc musl-dev linux-headers git jq yq-go zip bash just; do n=$((n+1)); [ "$n" -ge 15 ] && exit 1; echo "apk add retry $n/15 in 20s" >&2; sleep 20; done

ARG TARGETARCH

# We copy the go.mod/sum first, so the `go mod download` does not have to re-run if dependencies do not change.
COPY ./go.mod /app/go.mod
COPY ./go.sum /app/go.sum

WORKDIR /app

RUN echo "go mod cache: $(go env GOMODCACHE)"
RUN echo "go build cache: $(go env GOCACHE)"

# warm-up the cache
# go mod download has no built-in retry; loop so a transient module proxy drop doesn't flake CI.
# Already-downloaded modules are cached, so a retry only re-fetches what's missing.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build n=0; until go mod download; do n=$((n+1)); [ "$n" -ge 5 ] && exit 1; echo "go mod download retry $n/5 in 10s" >&2; sleep 10; done

# NOTE: the Dockerfile.dockerignore file effectively describes all dependencies
COPY . /app

# Most op-stack-go services embed op-core/superchain/bundle/superchain-configs.zip via
# //go:embed. It's gitignored and regenerated from the superchain-registry
# submodule, whose data is copied into the build context (see Dockerfile.dockerignore).
# Build it here in the shared builder stage — git-free, verifying against the
# committed .sha256 — so every Go build stage below links it.
RUN bash op-core/superchain/bundle/sync-superchain.sh

# We avoid copying the full .git dir into the build for just some metadata.
# Instead, specify:
# --build-arg GIT_COMMIT=$(git rev-parse HEAD)
# --build-arg GIT_DATE=$(git show -s --format='%ct')
ARG GIT_COMMIT
ARG GIT_DATE

ARG TARGETOS

# Show just version
RUN just --version

# separate docker-builds:
# - proxyd
# - any JS/TS/smart-contract builds

# Build the Go services, utilizing caches and share the many common packages.
# The "id" defaults to the value of "target", the cache will thus be reused during this build.
# "sharing" defaults to "shared", the cache will thus be available to other concurrent docker builds.

FROM --platform=$BUILDPLATFORM us-docker.pkg.dev/oplabs-tools-artifacts/images/cannon:v1.0.0 AS cannon-builder-v1-0-0
FROM --platform=$BUILDPLATFORM us-docker.pkg.dev/oplabs-tools-artifacts/images/cannon:v1.2.0 AS cannon-builder-v1-2-0
FROM --platform=$BUILDPLATFORM us-docker.pkg.dev/oplabs-tools-artifacts/images/cannon:v1.3.0 AS cannon-builder-v1-3-0
FROM --platform=$BUILDPLATFORM us-docker.pkg.dev/oplabs-tools-artifacts/images/cannon:v1.4.0 AS cannon-builder-v1-4-0
FROM --platform=$BUILDPLATFORM us-docker.pkg.dev/oplabs-tools-artifacts/images/cannon:v1.6.0 AS cannon-builder-v1-6-0

FROM --platform=$BUILDPLATFORM builder AS cannon-builder
ARG CANNON_VERSION=v0.0.0
# Copy cannon binaries from previous versions
COPY --from=cannon-builder-v1-0-0 /usr/local/bin/cannon ./cannon/multicannon/embeds/cannon-0
COPY --from=cannon-builder-v1-3-0 /usr/local/bin/cannon-1 ./cannon/multicannon/embeds/cannon-1
COPY --from=cannon-builder-v1-4-0 /usr/local/bin/cannon-2 ./cannon/multicannon/embeds/cannon-2
COPY --from=cannon-builder-v1-2-0 /usr/local/bin/cannon-3 ./cannon/multicannon/embeds/cannon-3
COPY --from=cannon-builder-v1-3-0 /usr/local/bin/cannon-4 ./cannon/multicannon/embeds/cannon-4
COPY --from=cannon-builder-v1-4-0 /usr/local/bin/cannon-5 ./cannon/multicannon/embeds/cannon-5
COPY --from=cannon-builder-v1-4-0 /usr/local/bin/cannon-6 ./cannon/multicannon/embeds/cannon-6
COPY --from=cannon-builder-v1-6-0 /usr/local/bin/cannon-7 ./cannon/multicannon/embeds/cannon-7
# Build current binaries
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd cannon && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$CANNON_VERSION" just cannon

FROM --platform=$BUILDPLATFORM builder AS op-wheel-builder
ARG OP_WHEEL_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-wheel && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_WHEEL_VERSION" just op-wheel

FROM --platform=$BUILDPLATFORM builder AS op-node-builder
ARG OP_NODE_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-node && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_NODE_VERSION" just op-node

FROM --platform=$BUILDPLATFORM builder AS op-challenger-builder
ARG OP_CHALLENGER_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-challenger && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_CHALLENGER_VERSION" just op-challenger

FROM --platform=$BUILDPLATFORM builder AS op-dispute-mon-builder
ARG OP_DISPUTE_MON_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-dispute-mon && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_DISPUTE_MON_VERSION" just op-dispute-mon

FROM --platform=$BUILDPLATFORM builder AS op-batcher-builder
ARG OP_BATCHER_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-batcher && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_BATCHER_VERSION" just op-batcher

FROM --platform=$BUILDPLATFORM builder AS enclave-tools-builder
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-batcher && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE just enclave-tools

FROM --platform=$BUILDPLATFORM builder AS op-proposer-builder
ARG OP_PROPOSER_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-proposer && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_PROPOSER_VERSION" just op-proposer

FROM --platform=$BUILDPLATFORM builder AS op-conductor-builder
ARG OP_CONDUCTOR_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-conductor && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_CONDUCTOR_VERSION" just op-conductor

FROM --platform=$BUILDPLATFORM builder AS da-server-builder
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-alt-da && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE just da-server

FROM --platform=$BUILDPLATFORM builder AS op-supernode-builder
ARG OP_SUPERNODE_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-supernode && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_SUPERNODE_VERSION" just op-supernode

FROM --platform=$BUILDPLATFORM builder AS op-interop-filter-builder
ARG OP_INTEROP_FILTER_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-interop-filter && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_INTEROP_FILTER_VERSION" just op-interop-filter

FROM --platform=$BUILDPLATFORM builder AS op-test-sequencer-builder
ARG OP_TEST_SEQUENCER_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-test-sequencer && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_TEST_SEQUENCER_VERSION" just op-test-sequencer

# Compile contracts in a glibc-based image (solc requires glibc, crashes on Alpine musl).
# Uses BUILDPLATFORM so it runs natively (no QEMU). Contract artifacts are platform-independent.
FROM --platform=$BUILDPLATFORM golang:1.26.11-bookworm AS op-deployer-contracts
ARG BUILDARCH
ENV GOFLAGS=-mod=readonly
RUN apt-get -o Acquire::Retries=8 update && apt-get -o Acquire::Retries=8 install -y --no-install-recommends curl jq git && rm -rf /var/lib/apt/lists/*
COPY ./go.mod /app/go.mod
COPY ./go.sum /app/go.sum
WORKDIR /app
# go mod download has no built-in retry; loop so a transient module proxy drop doesn't flake CI.
RUN --mount=type=cache,target=/go/pkg/mod n=0; until go mod download; do n=$((n+1)); [ "$n" -ge 5 ] && exit 1; echo "go mod download retry $n/5 in 10s" >&2; sleep 10; done
COPY . /app
# Install forge for the build platform (linux/glibc variant)
RUN <<-EOF
    set -e
    FOUNDRY_VERSION="$(jq -r '.forge' op-deployer/pkg/deployer/forge/version.json)"
    FOUNDRY_PLATFORM=linux_${BUILDARCH}
    FOUNDRY_URL="https://github.com/foundry-rs/foundry/releases/download/${FOUNDRY_VERSION}/foundry_${FOUNDRY_VERSION}_${FOUNDRY_PLATFORM}.tar.gz"
    DOWNLOAD_PATH="/tmp/forge.tar.gz"
    curl -fL --retry 5 --retry-all-errors --retry-delay 2 -o "${DOWNLOAD_PATH}" "${FOUNDRY_URL}"
    ACTUAL_SHA="$(sha256sum "${DOWNLOAD_PATH}" | awk '{print $1}')"
    EXPECTED_SHA="$(jq -r --arg arch "${FOUNDRY_PLATFORM}" '.checksums[$arch]' op-deployer/pkg/deployer/forge/version.json)"
    [ "${ACTUAL_SHA}" = "${EXPECTED_SHA}" ] || (echo "Forge checksum mismatch: Expected $EXPECTED_SHA, got $ACTUAL_SHA" && exit 1)
    tar -xzf "${DOWNLOAD_PATH}" -C /usr/local/bin forge
    rm "${DOWNLOAD_PATH}"
EOF
# Pre-install solc versions serially (matching .circleci install-solc-compilers) so
# forge's parallel jobs never race installing them (foundry-rs/foundry#4736).
# `forge build --use <version>` in an empty dir installs one version, compiles nothing.
RUN <<-EOF
    set -e
    cd "$(mktemp -d)"
    # Retry: forge doesn't retry the solc download itself.
    for version in 0.8.15 0.8.19 0.8.25 0.8.28; do
      n=0
      until forge build --use "${version}"; do
        n=$((n+1))
        [ "${n}" -ge 5 ] && exit 1
        echo "solc ${version} install retry ${n}/5 in 2s" >&2
        sleep 2
      done
    done
EOF
# Compile contracts and create artifacts tarball
RUN ./op-deployer/scripts/build-embedded-contracts.sh
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  go run ./op-deployer/pkg/deployer/artifacts/cmd/mktar \
    -base ./packages/contracts-bedrock \
    -out ./op-deployer/pkg/deployer/artifacts/forge-artifacts/artifacts.tzst \
    --exclude="*.t.sol"

FROM --platform=$BUILDPLATFORM builder AS op-deployer-builder
ARG OP_DEPLOYER_VERSION=v0.0.0
# Copy pre-compiled contract artifacts from the glibc-based contracts stage
COPY --from=op-deployer-contracts /app/op-deployer/pkg/deployer/artifacts/forge-artifacts/artifacts.tzst op-deployer/pkg/deployer/artifacts/forge-artifacts/artifacts.tzst
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  just GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_DEPLOYER_VERSION" op-deployer/build-go

FROM --platform=$BUILDPLATFORM builder AS op-dripper-builder
ARG OP_DRIPPER_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  cd op-dripper && GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_DRIPPER_VERSION" just op-dripper

FROM --platform=$BUILDPLATFORM builder AS op-faucet-builder
ARG OP_FAUCET_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_FAUCET_VERSION" \
  just op-faucet/op-faucet

FROM --platform=$BUILDPLATFORM builder AS op-interop-mon-builder
ARG OP_INTEROP_MON_VERSION=v0.0.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  GOOS=$TARGETOS GOARCH=$TARGETARCH GITCOMMIT=$GIT_COMMIT GITDATE=$GIT_DATE VERSION="$OP_INTEROP_MON_VERSION" \
  just op-interop-mon/op-interop-mon

# The Rust version must match rust/rust-toolchain.toml. We don't use "latest" to ensure reproducibility
FROM --platform=$BUILDPLATFORM rust:1.99.1 AS kona-host-builder
ARG TARGETARCH
# Install build dependencies and cross-compilation toolchains
RUN apt-get -o Acquire::Retries=8 update && apt-get -o Acquire::Retries=8 install -y --no-install-recommends \
  build-essential \
  libssl-dev \
  clang \
  pkg-config \
  gcc-aarch64-linux-gnu \
  gcc-x86-64-linux-gnu \
  && rm -rf /var/lib/apt/lists/*
# Copy the entire rust workspace since kona depends on sibling crates (op-alloy, alloy-op-evm, etc.)
COPY ./rust /rust
# kona-hardforks build.rs probes ancestor paths for the embedded NUT bundle JSON.
# Keep op-core as a sibling of /rust so Docker builds see the monorepo layout.
COPY ./op-core/nuts/bundles /op-core/nuts/bundles
WORKDIR /rust
# Map TARGETARCH to Rust target triple, install it, and build
RUN --mount=type=cache,target=/usr/local/cargo/registry --mount=type=cache,target=/rust/target \
  case "$TARGETARCH" in \
    amd64) RUST_TARGET=x86_64-unknown-linux-gnu ;; \
    arm64) RUST_TARGET=aarch64-unknown-linux-gnu ;; \
    *) echo "Unsupported architecture: $TARGETARCH" && exit 1 ;; \
  esac && \
  rustup target add "$RUST_TARGET" && \
  RUSTFLAGS="-C target-cpu=generic" cargo build --locked --bin kona-host --profile release-perf --target "$RUST_TARGET" && \
  cp "/rust/target/$RUST_TARGET/release-perf/kona-host" /kona-host

# celo: the digest pin on TARGET_BASE_IMAGE freezes its CA bundle, so a root CA
# removal (e.g. eMudhra's emSign ECC Root CA - G3, Oct 2026) never reaches the
# images. Upgrade the bundle at build time; the Go binaries read it for TLS.
# The version floor fails the build rather than ship an older bundle, and it
# changes this layer's cache key; raise it for the next removal.
# apk runs on BUILDPLATFORM because the release workflow cross-builds arm64
# without QEMU; the bundle is arch-independent, so only the file is copied over.
FROM --platform=$BUILDPLATFORM $TARGET_BASE_IMAGE AS ca-bundle
RUN n=0; until apk add --no-cache --upgrade 'ca-certificates-bundle>=20261020'; do n=$((n+1)); [ "$n" -ge 15 ] && exit 1; echo "apk add retry $n/15 in 20s" >&2; sleep 20; done

FROM $TARGET_BASE_IMAGE AS target-base
COPY --from=ca-bundle /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

FROM dhi.io/alpine-base:3.23 AS cannon-target
USER 0
COPY --from=cannon-builder /app/cannon/bin/cannon /usr/local/bin/
COPY --from=cannon-builder /app/cannon/multicannon/embeds/* /usr/local/bin/
CMD ["cannon"]

FROM target-base AS op-wheel-target
USER 0
COPY --from=op-wheel-builder /app/op-wheel/bin/op-wheel /usr/local/bin/
CMD ["op-wheel"]

FROM target-base AS op-node-target
USER 0
COPY --from=op-node-builder /app/op-node/bin/op-node /usr/local/bin/
CMD ["op-node"]

# The historical multicannon embeds are Alpine/musl-linked and Wolfi ships no musl
# package, so bundle the loader+libc (as the melange multicannon pipeline does).
FROM alpine:3.21@sha256:48b0309ca019d89d40f670aa1bc06e426dc0931948452e8491e3d65087abc07d AS musl-libs
RUN mkdir -p /musl && cp -a /lib/ld-musl-*.so.1 /lib/libc.musl-*.so.1 /musl/

# Also produce an op-challenger loaded with kona
FROM $CHALLENGER_TARGET_BASE_IMAGE AS op-challenger-target
RUN attempt=1; delay=1; until apk add --no-cache ca-certificates-bundle ca-certificates busybox glibc libgcc libstdc++ openssl; do [ "$attempt" -ge 11 ] && exit 1; echo "apk add attempt $attempt/11 failed; retrying in ${delay}s" >&2; sleep "$delay"; attempt=$((attempt+1)); delay=$((delay*2)); [ "$delay" -le 60 ] || delay=60; done
COPY --from=musl-libs /musl/ /lib/
COPY --from=op-challenger-builder /app/op-challenger/bin/op-challenger /usr/local/bin/
# Copy in cannon
COPY --from=cannon-builder /app/cannon/bin/cannon /usr/local/bin/
ENV OP_CHALLENGER_CANNON_BIN=/usr/local/bin/cannon
# Copy in kona-host (built from local kona/ source)
COPY --from=kona-host-builder /kona-host /usr/local/bin/kona-host
ENV OP_CHALLENGER_ASTERISC_KONA_SERVER=/usr/local/bin/kona-host
ENV OP_CHALLENGER_CANNON_KONA_SERVER=/usr/local/bin/kona-host
CMD ["op-challenger"]

FROM target-base AS op-dispute-mon-target
USER 0
COPY --from=op-dispute-mon-builder /app/op-dispute-mon/bin/op-dispute-mon /usr/local/bin/
CMD ["op-dispute-mon"]

FROM target-base AS op-batcher-target
USER 0
COPY --from=op-batcher-builder /app/op-batcher/bin/op-batcher /usr/local/bin/
CMD ["op-batcher"]

# Runs inside the AWS Nitro enclave.
FROM $ENCLAVE_BASE_IMAGE AS op-batcher-enclave-app
RUN apk add --no-cache libgcc bash socat trurl
COPY --from=op-batcher-builder /app/op-batcher/bin/op-batcher /usr/local/bin/
COPY op-batcher/enclave-entrypoint.bash /app/entrypoint.sh
RUN chmod +x /app/entrypoint.sh
ENTRYPOINT ["/app/entrypoint.sh"]

# Runs outside the enclave (published as op-batcher-tee).
# enclave-tools shells out to `enclaver` on $PATH to build the EIF. The version here
# MUST match the one the EIF is actually built with, since enclaver feeds PCR0: the
# CI build pipeline (EspressoSystems/tee-image-builder) pins v0.5.0.
FROM $ENCLAVE_BASE_IMAGE AS op-batcher-enclave-target
ARG ENCLAVER_VERSION=v0.5.0
ARG ENCLAVER_SHA256=c1a09f9dc4c687bf321bbfa0cf42451a3b1618457e21c39498884cd3bce0b3e3
RUN apk add --no-cache libgcc docker curl
RUN curl -fsSL "https://github.com/enclaver-io/enclaver/releases/download/${ENCLAVER_VERSION}/enclaver-linux-x86_64-${ENCLAVER_VERSION}.tar.gz" -o /tmp/enclaver.tar.gz \
  && echo "${ENCLAVER_SHA256}  /tmp/enclaver.tar.gz" | sha256sum -c \
  && tar xz --strip-components=1 -C /usr/local/bin "enclaver-linux-x86_64-${ENCLAVER_VERSION}/enclaver" < /tmp/enclaver.tar.gz \
  && rm -f /tmp/enclaver.tar.gz
COPY --from=enclave-tools-builder /app/op-batcher/bin/enclave-tools /usr/local/bin/
CMD ["enclave-tools"]

FROM target-base AS op-proposer-target
USER 0
COPY --from=op-proposer-builder /app/op-proposer/bin/op-proposer /usr/local/bin/
CMD ["op-proposer"]

FROM target-base AS op-conductor-target
USER 0
COPY --from=op-conductor-builder /app/op-conductor/bin/op-conductor /usr/local/bin/
CMD ["op-conductor"]

FROM target-base AS da-server-target
USER 0
COPY --from=da-server-builder /app/op-alt-da/bin/da-server /usr/local/bin/
CMD ["da-server"]

FROM target-base AS op-supernode-target
USER 0
COPY --from=op-supernode-builder /app/op-supernode/bin/op-supernode /usr/local/bin/
CMD ["op-supernode"]

FROM target-base AS op-interop-filter-target
USER 0
COPY --from=op-interop-filter-builder /app/op-interop-filter/bin/op-interop-filter /usr/local/bin/
CMD ["op-interop-filter"]

FROM target-base AS op-test-sequencer-target
USER 0
COPY --from=op-test-sequencer-builder /app/op-test-sequencer/bin/op-test-sequencer /usr/local/bin/
CMD ["op-test-sequencer"]

FROM dhi.io/alpine-base:3.23 AS op-deployer-target
USER 0
COPY --from=builder_foundry /usr/local/bin/forge /usr/local/bin/anvil /usr/local/bin/
COPY --from=op-deployer-builder /app/op-deployer/bin/op-deployer /usr/local/bin/
CMD ["op-deployer"]

FROM target-base AS op-dripper-target
USER 0
COPY --from=op-dripper-builder /app/op-dripper/bin/op-dripper /usr/local/bin/
CMD ["op-dripper"]

FROM target-base AS op-faucet-target
USER 0
COPY --from=op-faucet-builder /app/op-faucet/bin/op-faucet /usr/local/bin/
CMD ["op-faucet"]

FROM target-base AS op-interop-mon-target
USER 0
COPY --from=op-interop-mon-builder /app/op-interop-mon/bin/op-interop-mon /usr/local/bin/
CMD ["op-interop-mon"]
