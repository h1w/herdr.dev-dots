import { exec, home, notify, openOverlay, spaces, terminals } from "herdr";

function failed(body, title = "Sandbox file") {
  notify({ title, body, level: "error" });
  return "handled";
}

export async function handleLink({ link, source }) {
  // Never look up a remote terminal ID in the local Pool.
  if (source.machine || !source.terminal || source.terminal.includes("/")) return "pass";
  const terminal = terminals().find(item => item.address === source.terminal);
  if (!terminal?.created_ms) return "pass";
  const owner = { id: source.terminal, created_ms: terminal.created_ms, space_id: source.space ?? "" };
  if (link.kind === "url" && /^https?:\/\//i.test(link.raw ?? "")) {
    const active = spaces().find(space => space.active);
    if (!active || active.machine || active.id !== owner.space_id || terminal.state !== "live") return "pass";
    try {
      const result = await exec(`${home()}/.local/bin/herdr-pool`, ["browser", "--from-herdr", JSON.stringify({
        ...owner, url: link.raw,
      })], { timeout: 28000 });
      if (result.code !== 0) return "pass";
      const reply = JSON.parse(result.stdout);
      if (reply.state === "pass") return "pass";
      if (reply.state === "opened") return "handled";
      if (reply.state === "error") return failed("Could not open the Pool browser.", "Pool browser");
      return "pass";
    } catch {
      return "pass";
    }
  }
  // A printed sandbox: URI arrives as an unresolved /mnt/data/... (or workspace) file.
  const query = { ...owner, raw: link.raw };
  try {
    const result = await exec(`${home()}/.local/bin/herdr-pool`,
      ["sessions", "--artifact", JSON.stringify(query)], { timeout: 30000 });
    if (result.code !== 0) return failed("Could not check the file with Herdr Pool.");
    const { state, path, choices } = JSON.parse(result.stdout);
    if (state === "pass") return "pass";
    if (state === "choices" && Array.isArray(choices) && choices.length > 0 && typeof openOverlay === "function") {
      openOverlay({
        mod: "pool-side",
        kind: "popup",
        at: "pointer",
        width: 340,
        height: Math.min(360, 44 + choices.length * 30),
        props: { artifactChooser: { owner, choices } },
      });
      return "handled";
    }
    if (state === "missing") return failed("This file is missing from the sandbox.");
    if (state !== "ready" || !path?.startsWith("/")) return failed("This sandbox file cannot be previewed.");
    const opened = await exec("xdg-open", [path], { timeout: 10000 });
    if (opened.code !== 0) return failed("Could not open the file in its default application.");
    return "handled";
  } catch {
    return failed("Could not open the sandbox file.");
  }
}
