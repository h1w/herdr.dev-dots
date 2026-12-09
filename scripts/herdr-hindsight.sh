#!/usr/bin/env bash
set -euo pipefail

SCRIPT_PATH="$(readlink -f "${BASH_SOURCE[0]}")"
REPO_DIR="$(cd "$(dirname "$SCRIPT_PATH")/.." && pwd)"
COMPOSE_FILE="${REPO_DIR}/compose/hindsight/podman-compose.yml"
ENV_FILE="${REPO_DIR}/compose/hindsight/.env"
POOL_BIN="${HOME}/.local/bin/herdr-pool"

cmd="${1:-status}"

ensure_router_image() {
  if ! podman image exists localhost/herdr-opencode-router:latest; then
    podman build -t localhost/herdr-opencode-router:latest \
      -f "${REPO_DIR}/compose/hindsight/Containerfile.router" \
      "${REPO_DIR}"
  fi
}

check_llm_gate() {
  if [ ! -x "$POOL_BIN" ]; then
    echo "herdr-pool binary not found at $POOL_BIN" >&2
    exit 1
  fi
  local json
  json="$("$POOL_BIN" router status --env-file "$ENV_FILE")"
  if echo "$json" | grep -q '"can_start"[[:space:]]*:[[:space:]]*true'; then
    return 0
  fi
  echo "Blocked: Hindsight requires at least one enabled LLM source:" >&2
  echo "  1) Custom LLM configured in ${ENV_FILE}, OR" >&2
  echo "  2) OpenCode Go free models enabled with >=1 authorized OPENCODE account, OR" >&2
  echo "  3) OpenRouter free models enabled with >=1 enabled API key." >&2
  exit 2
}

case "$cmd" in
  start|up)
    check_llm_gate
    ensure_router_image
    podman-compose -f "$COMPOSE_FILE" up -d
    ;;
  stop|down)
    podman-compose -f "$COMPOSE_FILE" down
    ;;
  restart)
    check_llm_gate
    podman-compose -f "$COMPOSE_FILE" restart
    ;;
  rebuild)
    check_llm_gate
    podman build -t localhost/herdr-opencode-router:latest \
      -f "${REPO_DIR}/compose/hindsight/Containerfile.router" \
      "${REPO_DIR}"
    # Compose force-recreate also replaces running dependents. Remove only
    # the sidecar explicitly, then start missing containers without replacing others.
    podman rm --force --ignore --time 3 hindsight-opencode-router
    podman-compose -f "$COMPOSE_FILE" up -d --no-recreate --no-build
    ;;
  logs)
    shift || true
    podman-compose -f "$COMPOSE_FILE" logs --tail=80 "$@"
    ;;
  path)
    echo "$COMPOSE_FILE"
    ;;
  status)
    router_state="$(podman inspect --format '{{.State.Status}}' hindsight-opencode-router 2>/dev/null || echo 'stopped')"
    hs_state="$(podman inspect --format '{{.State.Status}}' hindsight-memory 2>/dev/null || echo 'stopped')"
    printf '{"compose_file":"%s","env_file":"%s","router_container":"%s","hindsight_container":"%s"}\n' \
      "$COMPOSE_FILE" "$ENV_FILE" "$router_state" "$hs_state"
    ;;
  *)
    echo "usage: herdr-hindsight <start|stop|restart|rebuild|status|logs|path>" >&2
    exit 1
    ;;
esac
