#!/usr/bin/env bash
set -euo pipefail

IDX="${1:-}"
if [[ ! "$IDX" =~ ^[0-9]+$ ]] || [[ "$IDX" -lt 1 ]]; then
  echo "Usage: $0 <number>   (e.g. $0 1, $0 2, $0 3)"
  echo "Opens an interactive Antigravity CLI (agy) session inside usage-streamer-<N> to sign in."
  exit 1
fi

CONTAINER="usage-streamer-${IDX}"
PORT=$((18700 + IDX))

if ! podman container exists "$CONTAINER"; then
  echo "Container '$CONTAINER' does not exist. Start the stack first:"
  echo "  podman-compose up -d --build"
  exit 1
fi

echo "================================================================"
echo " Signing in to ${CONTAINER}"
echo " 1. Copy the OAuth URL shown by agy and open it in your browser"
echo "    under account #${IDX}."
echo " 2. Paste the authorization code back into this terminal."
echo " 3. Once signed in, exit agy (Ctrl+D Ctrl+D or /exit)."
echo "    Auth tokens persist in micro-volume usage_streamer_${IDX}."
echo "================================================================"
echo ""

podman exec -it "$CONTAINER" /usr/local/bin/agy || true

echo ""
echo "Refreshing usage snapshot from http://127.0.0.1:${PORT}/usage?refresh=1 ..."
curl -sS "http://127.0.0.1:${PORT}/usage?refresh=1" || true
echo ""
