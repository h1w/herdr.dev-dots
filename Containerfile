# Stage 1: build static multi-harness Go daemon + fetch official static musl codex binary
FROM docker.io/library/golang:1.23-alpine AS builder
ARG CODEX_VERSION=rust-v0.174.0
WORKDIR /src

RUN apk add --no-cache curl tar

RUN mkdir -p /tmp/codex-dl \
    && curl -4 -fsSL --connect-timeout 15 --max-time 180 --retry 3 --retry-delay 2 "https://github.com/openai/codex/releases/download/${CODEX_VERSION}/codex-x86_64-unknown-linux-musl.tar.gz" \
       | tar -xz -C /tmp/codex-dl \
    && find /tmp/codex-dl -maxdepth 2 -type f -name 'codex*' | head -n 1 | xargs -I{} mv {} /codex \
    && chmod 0755 /codex \
    && rm -rf /tmp/codex-dl

COPY go.mod go.sum ./
COPY shared ./shared
COPY daemon/go.mod daemon/*.go ./daemon/
WORKDIR /src/daemon
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" -o /usage-streamer-daemon .

# Stage 2: minimal glibc runtime for bind-mounted `agy`, static `codex`, and CA certs only
FROM docker.io/library/debian:bookworm-slim
LABEL dev.herdr.usage-streamer.auth-providers="1"
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/* \
    && mkdir -p /vaults

COPY --from=builder /usage-streamer-daemon /usr/local/bin/usage-streamer-daemon
COPY --from=builder /codex /usr/local/bin/codex

ENV TERM=xterm-256color \
    SSH_CONNECTION="127.0.0.1 1 127.0.0.1 22" \
    LISTEN_ADDR=:8080

WORKDIR /tmp
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/usage-streamer-daemon"]
