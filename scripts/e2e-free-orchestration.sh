#!/usr/bin/env bash
set -euo pipefail

# End-to-end zero-cost orchestration verification suite using free OpenCode models.
# Exercises real `hc` + `herdr-pool` + `bwrap` + proxy bridge + free-model fallback +
# nested Space policy inheritance + OpenCode-orchestrating-OpenCode + parallel/resume flows.
#
# Usage:
#   ./scripts/e2e-free-orchestration.sh            # run all 4 scenarios
#   ./scripts/e2e-free-orchestration.sh 1 3        # run specific scenario numbers
#   E2E_MODEL=opencode/big-pickle ./scripts/e2e-free-orchestration.sh

MODEL="${E2E_MODEL:-opencode/big-pickle}"
MODEL_SHORT="${MODEL#opencode/}"
export HERDR_POOL_DISABLE_HINDSIGHT=1
TIMEOUT="${E2E_TIMEOUT:-180}"
RUN_TAG="e2e$$"

TMP_ROOT="$(mktemp -d /tmp/herdr-e2e-XXXXXX)"
SPACES_TO_RESET=()
TERMS_TO_CLEAN=()
PARALLEL_CHECK_PID=

log() { printf '\033[1;36m[E2E]\033[0m %s\n' "$*"; }
pass() { printf '\033[1;32m[PASS]\033[0m %s\n' "$*"; }
fail() { printf '\033[1;31m[FAIL]\033[0m %s\n' "$*" >&2; exit 1; }

cleanup() {
  set +e
  # A failed first turn or resume may leave the other check in hc wait.
  if [[ -n "$PARALLEL_CHECK_PID" ]]; then
    if jobs -pr | grep -Fxq "$PARALLEL_CHECK_PID"; then
      kill "$PARALLEL_CHECK_PID" 2>/dev/null
    fi
    wait "$PARALLEL_CHECK_PID" 2>/dev/null
  fi
  for t in "${TERMS_TO_CLEAN[@]}"; do
    hc kill "$t" >/dev/null 2>&1 || true
    hc rm "$t" >/dev/null 2>&1 || true
  done
  for sp in "${SPACES_TO_RESET[@]}"; do
    herdr-pool space reset "$sp" >/dev/null 2>&1 || true
  done
  rm -rf "$TMP_ROOT"
}
trap cleanup EXIT

require_bin() {
  command -v "$1" >/dev/null 2>&1 || fail "Missing required command: $1"
}

assert_term_exit0() {
  local name="$1"
  local info
  info="$(hc get --json "$name" 2>&1 || true)"
  if ! jq -e '.state == "finished" and .exit_code == 0' <<<"$info" >/dev/null 2>&1; then
    echo "--- hc get --json $name ---" >&2
    echo "$info" >&2
    echo "--- hc read $name ---" >&2
    hc read --lines 80 "$name" >&2 || true
    fail "Terminal $name did not finish with exit_code 0"
  fi
}

assert_tui_turn_done() {
  local name="$1"
  local min_turn="${2:-1}"
  local info
  info="$(hc get --json "$name" 2>&1 || true)"
  if ! jq -e --argjson mt "$min_turn" '.state == "live" and .status.app == "opencode" and (.status.state == "idle" or .status.state == "done") and (.turn >= $mt)' <<<"$info" >/dev/null 2>&1; then
    echo "--- hc get --json $name ---" >&2
    echo "$info" >&2
    echo "--- hc read $name ---" >&2
    hc read --lines 80 "$name" >&2 || true
    fail "Interactive TUI terminal $name did not complete turn >= $min_turn cleanly"
  fi
}

stop_term() {
  local name="$1"
  hc kill "$name" >/dev/null 2>&1 || true
  hc rm "$name" >/dev/null 2>&1 || true
}

assert_file_contains() {
  local path="$1"
  local pattern="$2"
  local desc="${3:-$path}"
  if [[ ! -f "$path" ]]; then
    fail "Expected file missing: $path ($desc)"
  fi
  if ! grep -q "$pattern" "$path"; then
    echo "--- Contents of $path ---" >&2
    cat "$path" >&2
    fail "File $path did not match /$pattern/ ($desc)"
  fi
}

require_bin herdr-pool
require_bin hc
require_bin jq
require_bin opencode
require_bin bwrap

# Pre-flight: ensure opencode-1 is present and exposes free models
log "Pre-flight: checking herdr-pool availability and free models ($MODEL)..."
AVAIL_JSON="$(herdr-pool available --full --cwd "$TMP_ROOT")"
if ! jq -e '.models_by_harness.opencode | length > 0' <<<"$AVAIL_JSON" >/dev/null; then
  fail "No eligible opencode account available (check keep_free_model_accounts and opencode-1)"
fi
if ! jq -e --arg m "$MODEL" '[.models_by_harness.opencode[] | select(.free == true) | .id] | index($m) != null' <<<"$AVAIL_JSON" >/dev/null; then
  log "Warning: $MODEL not in free catalog; picking first available free opencode model..."
  MODEL="$(jq -r '[.models_by_harness.opencode[] | select(.free == true) | .id][0] // empty' <<<"$AVAIL_JSON")"
  [[ -n "$MODEL" ]] || fail "No free opencode models found in catalog"
  MODEL_SHORT="${MODEL#opencode/}"
fi
log "Using free model: $MODEL (short: $MODEL_SHORT)"

run_s1() {
  log "=== Scenario 1: Direct sandboxed OpenCode worker + free-model auto-fallback + bwrap isolation ==="
  local ws="$TMP_ROOT/s1"
  mkdir -p "$ws"
  local tname="${RUN_TAG}-s1"
  TERMS_TO_CLEAN+=("$tname")

  local task="Perform these exact actions using bash/write tools:
1. Write 'SANDBOX_S1_OK' to $ws/s1_result.txt
2. Run a bash check and write the results to $ws/isolation.txt with these exact 4 lines:
   HERDR_SANDBOX=\${HERDR_SANDBOX:-UNSET}
   HC_SOCKET=\${HC_SOCKET:-UNSET}
   SSH_EXISTS=\$(test -d \"\$HOME/.ssh\" && echo YES || echo NO)
   POOL_BIN_SIZE=\$(stat -c %s \"\$HOME/.local/bin/herdr-pool\" 2>/dev/null || echo MISSING)
3. Reply with ONLY: DONE_S1"

  # Intentionally omit --model to test automatic free-model fallback when opencode-1 monthly_pct=0%
  hc run --bg --no-notify --name "$tname" --cwd "$ws" -- \
    herdr-pool run --manual --profile opencode/developer --account auto --autonomous --cwd "$ws" --task "$task" >/dev/null

  hc wait --timeout "$TIMEOUT" "$tname" >/dev/null
  assert_tui_turn_done "$tname" 1
  assert_file_contains "$ws/s1_result.txt" "SANDBOX_S1_OK" "Scenario 1 result file"
  assert_file_contains "$ws/isolation.txt" "HERDR_SANDBOX=1" "Sandbox marker env"
  assert_file_contains "$ws/isolation.txt" "HC_SOCKET=UNSET" "HC_SOCKET stripped"
  assert_file_contains "$ws/isolation.txt" "SSH_EXISTS=NO" "~/.ssh hidden"
  assert_file_contains "$ws/isolation.txt" "POOL_BIN_SIZE=0" "herdr-pool binary masked"

  stop_term "$tname"
  pass "Scenario 1 passed (interactive TUI + auto free-model fallback + clean hc wait turn 1 + bwrap isolation)"
}

run_s2() {
  log "=== Scenario 2: Cross-harness --role + --model routing + nested Space policy inheritance ==="
  local parent="$TMP_ROOT/s2_parent"
  local subrepo="$parent/subrepo"
  mkdir -p "$subrepo"
  git -C "$subrepo" init -q
  git -C "$subrepo" config user.email "e2e@local"
  git -C "$subrepo" config user.name "E2E"
  echo "init" > "$subrepo/README.md"
  git -C "$subrepo" add README.md
  git -C "$subrepo" commit -q -m "init"

  SPACES_TO_RESET+=("$parent")
  herdr-pool space set "$parent" --use-default-accounts=false --allowed-accounts=opencode-1 >/dev/null

  # Verify subrepo inherits parent's restricted Space policy (sanitized catalog exposes only opencode; --full confirms inherited_from)
  local avail
  avail="$(herdr-pool available --full --cwd "$subrepo")"
  local inh
  inh="$(jq -r '.policy.inherited_from // ""' <<<"$avail")"
  [[ "$inh" == "$parent" ]] || fail "Expected subrepo policy inherited_from=$parent, got '$inh'"

  # Verify non-opencode model is blocked by inherited Space policy
  if herdr-pool pick --cwd "$subrepo" --role developer --model gpt-6.2-sol >/dev/null 2>&1; then
    fail "Expected gpt-6.2-sol to be rejected under inherited opencode-1-only Space policy"
  fi

  # Route by --role + short model name (big-pickle -> opencode/big-pickle)
  local tname="${RUN_TAG}-s2"
  TERMS_TO_CLEAN+=("$tname")
  hc run --bg --no-notify --name "$tname" --cwd "$subrepo" -- \
    herdr-pool run --manual --role developer --model "$MODEL_SHORT" --account auto --autonomous --cwd "$subrepo" \
    --task "Write 'ROUTED_FREE_OK' to $subrepo/s2_routed.txt and reply ONLY: DONE_S2" >/dev/null

  hc wait --timeout "$TIMEOUT" "$tname" >/dev/null
  assert_tui_turn_done "$tname" 1
  assert_file_contains "$subrepo/s2_routed.txt" "ROUTED_FREE_OK" "Scenario 2 routed file"

  stop_term "$tname"
  pass "Scenario 2 passed (interactive TUI + nested Space inheritance + --role/--model auto-routing)"
}

run_s3() {
  log "=== Scenario 3: OpenCode orchestrator spawns sandboxed OpenCode worker via hc + herdr-pool ==="
  local ws="$TMP_ROOT/s3"
  mkdir -p "$ws"
  SPACES_TO_RESET+=("$ws")
  herdr-pool space set "$ws" --use-default-accounts=false --allowed-accounts=opencode-1 >/dev/null

  local orch_name="${RUN_TAG}-s3-orch"
  local child_name="${RUN_TAG}-s3-worker"
  TERMS_TO_CLEAN+=("$child_name" "$orch_name")

  local orch_prompt="You are a Herdr orchestrator running on the host. Follow these exact steps:
1. Read /home/bpqvg/.config/opencode/skills/herdr-pool-orchestrator/SKILL.md (skim the launch/wait workflow).
2. Run: herdr-pool available --cwd $ws
3. Do NOT create $ws/subagent_proof.txt yourself. You MUST delegate it to a sandboxed worker using this exact command (keep single quotes around the task):
   hc run --bg --no-notify --name $child_name --cwd $ws -- herdr-pool run --manual --role developer --model $MODEL_SHORT --account auto --autonomous --cwd $ws --task 'Run a bash command to write $ws/subagent_proof.txt with 3 lines: MARKER=FROM_SANDBOXED_WORKER, HERDR_SANDBOX=(value of env var HERDR_SANDBOX from printenv), and HERDR_POOL_ACCOUNT=(value of env var HERDR_POOL_ACCOUNT from printenv). Then reply DONE_WORKER.'
4. Wait for the worker to finish using: hc wait --timeout 120 $child_name
5. Inspect output with: hc read --lines 40 $child_name and verify $ws/subagent_proof.txt exists.
6. Stop and clean up the interactive worker terminal with: hc kill $child_name && hc rm $child_name
7. Reply with ONLY: ORCHESTRATION_VERIFIED"

  # Run outer OpenCode orchestrator on host inside an hc terminal (so HC_SOCKET / HC_TERMINAL_ID are present)
  hc run --bg --no-notify --name "$orch_name" --cwd "$ws" -- \
    opencode run --standalone --auto --model "$MODEL" -- "$orch_prompt" >/dev/null

  hc wait --timeout "$((TIMEOUT + 180))" "$orch_name" >/dev/null
  assert_term_exit0 "$orch_name"

  local orch_out
  orch_out="$(hc read --lines 80 "$orch_name")"
  if ! grep -q "ORCHESTRATION_VERIFIED" <<<"$orch_out"; then
    echo "--- Orchestrator output ---" >&2
    echo "$orch_out" >&2
    fail "Outer OpenCode orchestrator did not report ORCHESTRATION_VERIFIED"
  fi

  # Cryptographic proof: HERDR_SANDBOX=1 and HERDR_POOL_ACCOUNT=opencode-1 only exist inside bwrap!
  assert_file_contains "$ws/subagent_proof.txt" "FROM_SANDBOXED_WORKER" "Subagent proof marker"
  assert_file_contains "$ws/subagent_proof.txt" "HERDR_SANDBOX=1" "Proof file written INSIDE bwrap sandbox"
  assert_file_contains "$ws/subagent_proof.txt" "HERDR_POOL_ACCOUNT=opencode-1" "Proof account lease"

  hc rm "$orch_name" >/dev/null 2>&1 || true
  pass "Scenario 3 passed (OpenCode orchestrator delegated to sandboxed OpenCode worker via hc + herdr-pool)"
}

run_s4() {
  log "=== Scenario 4: Parallel OpenCode workers + independent result checks + multi-turn --session-id --resume ==="
  local ws="$TMP_ROOT/s4"
  mkdir -p "$ws"
  local sid="e2e-resume-${RUN_TAG}"
  local ta="${RUN_TAG}-s4-a"
  local tb="${RUN_TAG}-s4-b"
  local tr="${RUN_TAG}-s4-res"
  TERMS_TO_CLEAN+=("$ta" "$tb" "$tr")

  hc run --bg --no-notify --name "$ta" --cwd "$ws" -- \
    herdr-pool run --manual --profile opencode/developer --model "$MODEL" --account auto --autonomous \
    --session-id "$sid" --cwd "$ws" \
    --task "Write 'PART_A_OK' to $ws/part_a.txt. Also remember this secret code for the next turn: ORBIT-9421. Reply ONLY: DONE_A" >/dev/null

  hc run --bg --no-notify --name "$tb" --cwd "$ws" -- \
    herdr-pool run --manual --profile opencode/developer --model "$MODEL" --account auto --autonomous \
    --cwd "$ws" \
    --task "Write 'PART_B_OK' to $ws/part_b.txt. Reply ONLY: DONE_B" >/dev/null

  # Standalone runs may have no hc parent for --children any. Check B
  # independently so either result can be verified first and A can resume.
  (
    hc wait --timeout "$TIMEOUT" "$tb" >/dev/null
    assert_tui_turn_done "$tb" 1
    assert_file_contains "$ws/part_b.txt" "PART_B_OK" "Parallel worker B"
    stop_term "$tb"
  ) &
  PARALLEL_CHECK_PID=$!

  hc wait --timeout "$TIMEOUT" "$ta" >/dev/null
  assert_tui_turn_done "$ta" 1
  assert_file_contains "$ws/part_a.txt" "PART_A_OK" "Parallel worker A"
  stop_term "$ta"

  # Turn 2: resume the same session ID in a new interactive TUI and verify memory persistence via --continue
  hc run --bg --no-notify --name "$tr" --cwd "$ws" -- \
    herdr-pool run --profile opencode/developer --model "$MODEL" --account auto --autonomous \
    --session-id "$sid" --resume --cwd "$ws" \
    --task "What was the secret code from the previous turn? Write ONLY that exact secret code to $ws/resume_token.txt and reply DONE_RESUME." >/dev/null

  hc wait --timeout "$TIMEOUT" "$tr" >/dev/null
  assert_tui_turn_done "$tr" 1
  assert_file_contains "$ws/resume_token.txt" "ORBIT-9421" "Resumed TUI session remembered secret code"
  stop_term "$tr"

  wait "$PARALLEL_CHECK_PID"
  PARALLEL_CHECK_PID=
  pass "Scenario 4 passed (parallel interactive TUI workers + --session-id --resume multi-turn memory)"
}

SCENARIOS=("$@")
if [[ ${#SCENARIOS[@]} -eq 0 ]]; then
  SCENARIOS=(1 2 3 4)
fi

for sc in "${SCENARIOS[@]}"; do
  case "$sc" in
    1) run_s1 ;;
    2) run_s2 ;;
    3) run_s3 ;;
    4) run_s4 ;;
    *) fail "Unknown scenario '$sc' (valid: 1 2 3 4)" ;;
  esac
done

echo
pass "ALL REQUESTED FREE E2E ORCHESTRATION SCENARIOS PASSED (${SCENARIOS[*]})!"
