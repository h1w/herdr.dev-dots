#!/usr/bin/env bash
set -euo pipefail

# Strip hc exec's scope marker so detached Hindsight containers survive after
# remote `hc exec --on <machine> -- herdr-hindsight up|restart|rebuild` exits.
unset HC_SCOPE

SCRIPT_PATH="$(readlink -f "${BASH_SOURCE[0]}")"
if [[ -n "${HERDR_HINDSIGHT_REPO_DIR:-}" ]]; then
  REPO_DIR="$HERDR_HINDSIGHT_REPO_DIR"
else
  REPO_DIR="$(cd "$(dirname "$SCRIPT_PATH")/.." && pwd)"
fi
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
  if printf '%s' "$json" | python3 -c 'import json, sys; data = json.load(sys.stdin); sys.exit(0 if isinstance(data, dict) and data.get("can_start") is True else 1)' 2>/dev/null; then
    # Only the quota directory is writable by the router.
    mkdir -p -m 700 "${HOME}/.local/share/herdr-pool/quotas"
    return 0
  fi
  echo "Blocked: enable a model with a connected provider in Herdr Pool → Hindsight, or configure a direct LLM in ${ENV_FILE}." >&2
  exit 2
}

case "$cmd" in
  start|up)
    check_llm_gate
    ensure_router_image
    # Start both services in compose order. Without --no-deps, podman-compose
    # pins the router's container ID in hindsight-memory via --requires.
    podman-compose -f "$COMPOSE_FILE" up -d --no-deps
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
    if podman container exists hindsight-opencode-router && podman container exists hindsight-memory; then
      router_id="$(podman inspect --format '{{.Id}}' hindsight-opencode-router)"
      dependencies="$(podman inspect --format '{{.Dependencies}}' hindsight-memory)"
      if [[ -n "$router_id" && "$dependencies" == *"$router_id"* ]]; then
        echo "Hindsight still requires the old router ID. Recreate the memory container once with --no-deps during maintenance (see README, Running the memory service). Both containers are unchanged." >&2
        exit 3
      fi
    fi
    podman build -t localhost/herdr-opencode-router:latest \
      -f "${REPO_DIR}/compose/hindsight/Containerfile.router" \
      "${REPO_DIR}"
    # Compose force-recreate also replaces running dependents. Remove only
    # the sidecar explicitly, then start missing containers without replacing others.
    podman rm --force --ignore --time 3 hindsight-opencode-router
    podman-compose -f "$COMPOSE_FILE" up -d --no-deps --no-recreate --no-build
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
    python3 -c 'import json, sys; print(json.dumps({"compose_file": sys.argv[1], "env_file": sys.argv[2], "router_container": sys.argv[3], "hindsight_container": sys.argv[4]}))' \
      "$COMPOSE_FILE" "$ENV_FILE" "$router_state" "$hs_state"
    ;;
  *)
    echo "usage: herdr-hindsight <start|stop|restart|rebuild|status|logs|path>" >&2
    exit 1
    ;;
esac
