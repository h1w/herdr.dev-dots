import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtempSync, mkdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const script = fileURLToPath(new URL("../scripts/herdr-hindsight.sh", import.meta.url));

function fixture(t, action, linked = false) {
  const home = mkdtempSync(join(tmpdir(), "hindsight-sidecar-"));
  t.after(() => rmSync(home, { recursive: true, force: true }));
  const bin = join(home, ".local/bin");
  mkdirSync(bin, { recursive: true });
  const stub = (name, body) => writeFileSync(join(bin, name), "#!/bin/sh\n" + body + "\n", { mode: 0o700 });
  stub("herdr-pool", `echo '{"can_start":true}'`);
  stub("podman", `
    echo "podman $*" >> "$HOME/commands"
    case "$*" in
      "inspect "*"hindsight-opencode-router") echo abc123 ;;
      "inspect "*"hindsight-memory") echo "$DEPS" ;;
    esac
  `);
  stub("podman-compose", 'echo "compose $*" >> "$HOME/commands"');
  const result = spawnSync("bash", [script, action], {
    env: { HOME: home, PATH: bin + ":/usr/bin:/bin", DEPS: linked ? "[abc123]" : "[]" },
    encoding: "utf8",
  });
  assert.equal(statSync(join(home, ".local/share/herdr-pool/quotas")).mode & 0o777, 0o700);
  return { ...result, commands: readFileSync(join(home, "commands"), "utf8") };
}

test("Hindsight starts without pinning a specific router container", (t) => {
  for (const action of ["start", "rebuild"]) {
    const { status, stderr, commands } = fixture(t, action);
    assert.equal(status, 0, stderr);
    assert.match(commands, /compose .* up -d --no-deps/);
    if (action === "rebuild") {
      assert.match(commands, /podman rm .*hindsight-opencode-router/);
      assert.match(commands, /--no-recreate --no-build/);
      assert.doesNotMatch(commands, /podman rm .*hindsight-memory|--force-recreate/);
    }
  }
});

test("Hindsight rebuild detects a legacy dependency before replacing anything", (t) => {
  const { status, stderr, commands } = fixture(t, "rebuild", true);
  assert.equal(status, 3);
  assert.match(stderr, /requires the old router ID/);
  assert.doesNotMatch(commands, /podman (build|rm|stop)|compose /);
});
