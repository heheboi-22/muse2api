# syntax=docker/dockerfile:1

FROM node:24-slim AS frontend-builder

WORKDIR /src/frontend
RUN npm install -g pnpm@12

COPY frontend/package.json frontend/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile --ignore-scripts

COPY frontend/ ./
RUN pnpm build

FROM golang:1.23-bookworm AS builder

WORKDIR /src/golang

COPY golang/go.mod golang/go.sum ./
RUN go mod download

COPY golang/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/muse2api ./cmd/muse2api

FROM debian:bookworm-slim AS runtime

ENV DEBIAN_FRONTEND=noninteractive \
    TZ=Asia/Shanghai \
    MUSE2API_HOME=/app \
    MUSE2API_HOST=0.0.0.0 \
    MUSE2API_PORT=18610 \
    MUSE2API_CHROMIUM=/usr/bin/chromium \
    MUSE2API_CDP_PORT=19210

ARG BUILD_SHA=
ENV MUSE2API_BUILD_SHA=$BUILD_SHA
LABEL org.opencontainers.image.revision=$BUILD_SHA

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    chromium \
    curl \
    ffmpeg \
    fonts-liberation \
    fonts-noto-cjk \
    fonts-noto-color-emoji \
    git \
    procps \
    tini \
    tzdata \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY --from=builder /out/muse2api /app/muse2api
COPY --from=frontend-builder /src/frontend/dist /app/frontend/dist
COPY version.json /app/
COPY extension /app/extension
COPY tools /app/tools

RUN mkdir -p /app/data /app/data/media /app/data/thumbnails /app/data/downloads

EXPOSE 18610

ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["/app/muse2api"]
