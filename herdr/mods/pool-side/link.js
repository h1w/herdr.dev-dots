import { exec, home, notify, terminals } from "herdr";

function failed(body) {
  notify({ title: "Sandbox file", body, level: "error" });
  return "handled";
}

export async function handleLink({ link, source }) {
  // A printed sandbox: URI arrives as an unresolved /mnt/data/... file.
  // Never look up a remote terminal ID in the local Pool.
  if (source.machine || !source.terminal || source.terminal.includes("/")) return "pass";
  const terminal = terminals().find(t => t.address === source.terminal);
  if (!terminal?.created_ms) return "pass";
  const query = {
    id: source.terminal,
    created_ms: terminal.created_ms,
    space_id: source.space ?? "",
    raw: link.raw,
  };
  try {
    const result = await exec(`${home()}/.local/bin/herdr-pool`,
      ["sessions", "--artifact", JSON.stringify(query)], { timeout: 15000 });
    if (result.code !== 0) return failed("Could not check the file with Herdr Pool.");
    const { state, path } = JSON.parse(result.stdout);
    if (state === "pass") return "pass";
    if (state === "missing") return failed("This file is missing from the sandbox.");
    if (state !== "ready" || !path?.startsWith("/")) return failed("This sandbox file cannot be previewed.");
    const opened = await exec("xdg-open", [path], { timeout: 10000 });
    if (opened.code !== 0) return failed("Could not open the file in its default application.");
    return "handled";
  } catch {
    return failed("Could not open the sandbox file.");
  }
}
