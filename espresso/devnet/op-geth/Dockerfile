# op-geth for the Espresso compose devnet (espresso/docker-compose.yml).
#
# Builds geth from the module that go.mod replaces github.com/ethereum/go-ethereum
# with (celo-org/op-geth), so the devnet runs the same execution client the Go
# services are built against. Build context: the repository root.

# Keep in step with the toolchain line of go.mod and ops/docker/op-stack-go.
FROM golang:1.26.11-alpine3.23 AS builder
RUN apk add --no-cache gcc musl-dev linux-headers jq
WORKDIR /app
COPY go.mod go.sum ./
# geth is built in its own module, with op-geth's go.mod and go.sum: cmd/geth
# needs packages the monorepo does not import, and resolving them against the
# monorepo's module graph mixes incompatible genproto modules.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  set -eu; \
  replacement=$(go mod edit -json | jq -r '.Replace[] | select(.Old.Path == "github.com/ethereum/go-ethereum") | "\(.New.Path)@\(.New.Version)"'); \
  echo "building geth from ${replacement}"; \
  cp -r "$(go mod download -json "${replacement}" | jq -r .Dir)" /src; \
  chmod -R u+w /src; \
  cd /src && go build -ldflags '-linkmode external -extldflags "-static"' -o /geth ./cmd/geth

FROM alpine:3.23
RUN apk add --no-cache bash curl jq
COPY --from=builder /geth /usr/local/bin/geth
COPY --chmod=755 espresso/devnet/op-geth/op-geth-init.sh /op-geth-init.sh
RUN mkdir -p /data
WORKDIR /data
EXPOSE 8546 8552
ENTRYPOINT ["/op-geth-init.sh"]
