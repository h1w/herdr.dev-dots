# Stage 1: build a tiny static Go HTTP daemon (zero runtime deps)
FROM docker.io/library/golang:1.23-alpine AS builder
WORKDIR /src
COPY daemon/go.mod daemon/*.go ./
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" -o /agy-usage-daemon .

# Stage 2: minimal glibc runtime for bind-mounted `agy` + CA certs only
FROM docker.io/library/debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/* \
    && mkdir -p /data

COPY --from=builder /agy-usage-daemon /usr/local/bin/agy-usage-daemon

ENV HOME=/data \
    XDG_CONFIG_HOME=/data/.config \
    XDG_DATA_HOME=/data/.local/share \
    XDG_CACHE_HOME=/data/.cache \
    SSH_CONNECTION="127.0.0.1 1 127.0.0.1 22" \
    TERM=xterm-256color \
    LISTEN_ADDR=:8080

WORKDIR /data
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/agy-usage-daemon"]
