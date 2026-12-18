# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM node:22-bookworm-slim AS web-builder

WORKDIR /src/web

RUN npm install -g pnpm@12.26.0

COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile

COPY web/ ./
RUN pnpm run build

FROM --platform=$BUILDPLATFORM golang:1-bookworm AS builder

ARG TARGETOS=linux
ARG TARGETARCH

WORKDIR /src

# Allow Go to fetch the exact toolchain version declared in go.mod if newer than the base image.
ENV GOTOOLCHAIN=auto

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/roboluked ./cmd/roboluked

FROM debian:trixie-slim AS runtime

# Cache-buster arg set by CI (e.g. weekly key) so OS security patches are refreshed regularly.
ARG APT_CACHE_BUSTER=default

RUN : "${APT_CACHE_BUSTER}" \
    && DEBIAN_FRONTEND=noninteractive apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    ca-certificates \
    tzdata \
    python3 \
    && rm -rf /var/lib/apt/lists/*

COPY --from=ghcr.io/astral-sh/uv:latest /uv /uvx /usr/local/bin/

RUN groupadd --gid 10001 --system runner \
    && useradd --uid 10001 --gid 10001 --system --no-create-home --shell /usr/sbin/nologin runner

WORKDIR /app
RUN mkdir -p /app/data /app/jobs /app/uv-cache /app/tools /app/stores \
    && chown runner:runner /app/uv-cache

COPY --from=builder /out/roboluked /app/roboluked
COPY --from=web-builder /src/web/dist /app/web/dist

ENV TZ=Asia/Tokyo \
    UV_CACHE_DIR=/app/uv-cache

EXPOSE 8080 8081

ENTRYPOINT ["/app/roboluked"]
CMD ["-config", "/app/data/config.yaml"]
