import { View, div } from "gpui-kit";
import { h_flex, v_flex } from "gpui-base";
import { closeOverlay, exec, focused, home, props, spaces, terminals, theme } from "herdr";

const VIEWPORTS = [
  ["Fit pane", "reset"],
  ["Desktop", "desktop"],
  ["Laptop", "laptop"],
  ["Phone", "iphone"],
  ["Tablet", "ipad"],
];

export default class PoolBrowser extends View {
  init() {
    const focus = focused();
    const terminal = (terminals() ?? []).find((item) => item.address === focus?.terminal && item.state === "live" && item.machine == null &&
      Number.isFinite(item.created_ms) && item.created_ms > 0);
    const space = (spaces() ?? []).find((item) => item.active && item.machine == null);
    this.target = focus?.terminal && terminal && space
      ? { id: focus.terminal, created_ms: terminal.created_ms, space_id: space.id }
      : null;
    this.error = false;
    this.busy = false;
  }

  apply(viewport, cx) {
    if (this.busy) return;
    if (!this.target) {
      this.error = true;
      cx.notify();
      return;
    }
    this.busy = true;
    this.error = false;
    cx.notify();
    cx.spawn(async (cx) => {
      try {
        const { id, created_ms, space_id } = this.target;
        const live = terminals().find(item => item.address === id && item.state === "live" && item.machine == null && item.created_ms === created_ms);
        if (!live || !Number.isFinite(created_ms) || created_ms <= 0) throw new Error("stale target");
        const result = await exec(home() + "/.local/bin/herdr-pool", ["browser", "--from-view", JSON.stringify({
          id, created_ms, space_id, viewport,
        })], { timeout: 15000 });
        const reply = result?.code === 0 && typeof result.stdout === "string" ? JSON.parse(result.stdout) : null;
        if (reply?.state === "opened") closeOverlay(props()?.overlay);
        else this.error = true;
      } catch (_error) {
        this.error = true;
      } finally {
        this.busy = false;
        cx.notify();
      }
    });
  }

  render() {
    const t = theme();
    return v_flex().size_full().gap(14).p(18).text_color(t.foreground)
      .child(div().text_size(17).font_semibold().child("Browser"))
      .child(div().text_size(12).text_color(t.muted)
        .child("You and this orchestrator share the active tab. Logins are shared within this Space."))
      .child(v_flex().gap(6).child(div().text_size(12).text_color(t.dim).child("Page size"))
        .child(h_flex().gap(5).children(VIEWPORTS.map(([label, value]) => {
          return div().id(`browser-size-${value}`).px(9).py(7).rounded(7).text_size(11)
            .border(1).border_color(t.border)
            .bg(t.background)
            .text_color(t.foreground)
            .hover((s) => s.bg(t.hover)).cursor_pointer()
            .on_click((_event, cx) => this.apply(value, cx))
            .child(label);
        }))))
      .when(this.error, (el) => el.child(div().text_size(12).text_color(t.blocked).child("Could not apply page size.")))
      .when(this.busy, (el) => el.child(div().text_size(12).text_color(t.muted).child("Applying…")));
  }
}
