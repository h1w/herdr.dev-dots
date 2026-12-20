# How Pool coordinates workers

The [launch policy](../cmd/herdr-pool/orchestrators.go) supplies the rules every system orchestrator needs on every turn. The editable profile supplies the team's priorities. The [shared skill](../skills/herdr-pool-orchestrator/SKILL.md) contains procedures and runnable examples for each decision. Rereading the skill picks up an update. New launch instructions take effect when the harness starts.

## What shaped the policy

| Public material reviewed | Decision for Pool |
|---|---|
| Orca IDE [skill](https://github.com/stablyai/orca/blob/973f96230ce8e04602df327da784fb655949e874/skills/orchestration/SKILL.md), [coordinator loop](https://github.com/stablyai/orca/blob/973f96230ce8e04602df327da784fb655949e874/src/cli/skills/guides/orchestration/references/coordinator-loop.md), [dispatch prompt](https://github.com/stablyai/orca/blob/973f96230ce8e04602df327da784fb655949e874/src/main/runtime/orchestration/workers/launch/worker-dispatch-preamble.ts) and [recovery](https://github.com/stablyai/orca/blob/973f96230ce8e04602df327da784fb655949e874/src/cli/skills/guides/orchestration/references/recovery-and-cleanup.md) | Give each objective a known owner, base and completion checks. Track delivery, a returned turn, verified work and process exit separately. Bind a report to the current terminal and turn. Use the Pool run ID for recovery. Core has no Orca mailbox or dispatch receipts. |
| [Herdr session skill](https://github.com/herdrdev/herdr/blob/fc0f99a5c54e40e60270c4f91c20ebaef03bb924/skills/herdr/SKILL.md), [Herdr App manual](https://github.com/herdrdev/herdr-app/blob/11ca88ff7f968cf7bb6503b9707893ebb7b53bef/src/SKILL.md) and [app instructions](https://github.com/herdrdev/herdr-app/blob/11ca88ff7f968cf7bb6503b9707893ebb7b53bef/defaults/AGENTS.md) | Verify session, foreground program and target before typing. Keep the user's focus and input intact. Pool uses Core terminal addresses and the current Space ID even when several Spaces have one folder. |
| [Herdr Core manual](https://github.com/herdrdev/herdr-core/blob/87897769d249586853732804463d7932d8b5fcde/crates/herdr-core/src/SKILL.md) and the installed `hc --skill` | Use Core for terminal mechanics. Pool workers have no parent control socket. Collect every ready result with `hc wait --children any` and `hc read`. Resolve optional questions and setup screens within the user's authority. Never rely on a child sending a completion message. |
| T3 Code [orchestrator prompt](https://github.com/pingdotgg/t3code/blob/19291d045762698d2b1350bd78ac702c35d6c8be/packages/provider-core/src/server/orchestrationInstructions.ts), [runtime instructions](https://github.com/pingdotgg/t3code/blob/19291d045762698d2b1350bd78ac702c35d6c8be/packages/provider-core/src/server/runtimeInstructions.ts) and [interruption recovery](https://github.com/pingdotgg/t3code/blob/19291d045762698d2b1350bd78ac702c35d6c8be/apps/server/src/orchestration-v2/restartSteerPrompt.ts) | Keep frequent decisions in the launch prompt. Check the actual execution environment. Give a reviewer the real patch, including new files. Reconcile interrupted sends before retrying. Use Pool capacity and JEV for Space workers. T3 tools and its provider-specific input limits belong to T3. |

The Herdr and Core references are published agent manuals and app instructions. They do not establish what private prompts a hosted model might receive.

## Acceptance examples

| Event | Expected behavior |
|---|---|
| A worker is created, then the launch receipt disappears | Match the child, run and worktree. Check whether the task arrived before sending anything. Keep one writer. |
| One wait reports a failed test and a question while a third worker runs | Read both. Resolve the visible question if authorized and send the failing check to its owner. Only dependent work waits. |
| A question closes before a notice arrives | Verify the current foreground and turn. Send no keys to an unrelated screen. Read each new confirmation before submitting it. |
| Work is interrupted or the user narrows scope | Reconcile history and edits, then stop or steer only affected owners. Keep partial changes. A request to explain does not authorize edits. |
| A stopped chat has no Space ID and its managed checkout was removed | Find the run with `history --unassigned`. Start in the surviving Space folder. For open-only, use `--resume` and `--no-prompt`. Avoid creating a new task. |
| The first response times out | Check whether any work started. A timeout alone cannot establish quota exhaustion. For confirmed quota, preserve state and use native resume or handoff according to harness support. |
| The work is accepted but the user wants the chat kept open | Keep the worker and checkout. After verified exit remove only a clean, unused checkout allocated for that worker. Preserve the branch. |

## Delivery and tests

Pool recognizes complete earlier bundled prompts after whitespace normalization and removal of Pool's own cleanup lines. It resolves those defaults in memory. An additional team instruction or an edited seed keeps the profile custom. The mandatory policy precedes the profile even when the profile is empty. Worker prompts and shared team skills are separate.

| Harness | Where Pool delivers the orchestrator prompt |
|---|---|
| Codex | TOML `developer_instructions` launch argument |
| AGY | Read-only `GEMINI.md` mount |
| OpenCode and ZCode | Managed block in the staged `AGENTS.md` |
| Kimi | Staged `SYSTEM.md` with the native base prompt retained |

Run `go test ./cmd/herdr-pool -run 'Orchestrator|AvailablePayload|HindsightLaunch'` for routing, saved prompts, mounts and repeated launches. Run `bash tests/install-orchestrator-skill.test.sh` for publication and custom skill preservation. On a host with the native CLI, `python3 -B tests/codex-questions-native.e2e.py` checks the parent instructions and skill path in a real Codex request, worker separation, the notice and answer flow. The local model fixture scripts the answer. These tests establish delivery and terminal behavior. They cannot guarantee every model decision.
