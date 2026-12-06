import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

// The right panel's meters after the agent changes model in the middle of a
// chat (a fallback switch, config_changed): they show the account the agent
// runs on now, never the one it left.
const h = vi.hoisted(() => ({ routes: new Map(), calls: [], entries: [], ring: null }));

vi.mock("@tauri-apps/api/webviewWindow", () => ({
  getCurrentWebviewWindow: () => ({
    listen: async (_name, fn) => {
      h.ring = fn;
      return () => {};
    },
  }),
}));

vi.mock("../../lib/engine/commands.js", () => ({
  api: async (method, path, query, body, callId) => {
    h.calls.push({ method, path, query, body, callId });
    const route = h.routes.get(`${method} ${path}`);
    if (typeof route === "function") return route({ query, body, callId });
    if (route !== undefined) return route;
    if (method === "GET") return Promise.reject({ code: "not_found", message: `no answer for GET ${path}` });
    return null;
  },
  api_abort: async () => true,
  engine_set_current_session: async () => null,
  events_take: async () => h.entries.splice(0),
  lastClipboardWrite: () => null,
}));

const tick = () => new Promise((resolve) => setTimeout(resolve, 0));
async function settle(rounds = 8) {
  for (let i = 0; i < rounds; i += 1) await tick();
}
async function deliver(...entries) {
  h.entries.push(...entries);
  h.ring?.();
  await settle();
}
const ev = (type, event, payload) => ({ kind: "event", type, event, payload });

const reading = (kind, used, account = "") => ({
  kind,
  account,
  state: "ready",
  read_at: "2026-10-22T10:00:00Z",
  windows: [{ name: "5h", used, resets_at: "2099-01-01T00:00:00Z" }],
});

// The folder's agent info: its state only; each chat owns its model.
const agent = () => ({ is_ready: true, is_busy: false, agent: "coder" });

const fiveHourLeft = (meters) => meters.find((m) => m.id === "limit_5h")?.left;

let limits;
let workspace;
let panel;

beforeEach(async () => {
  vi.resetModules();
  h.routes.clear();
  h.calls.length = 0;
  h.entries.length = 0;
  h.ring = null;
  vi.stubGlobal("requestAnimationFrame", (fn) => setTimeout(() => fn(0), 0));
  const events = await import("../../lib/engine/events.js");
  limits = await import("../../lib/stores/limits.svelte.js");
  workspace = await import("../../lib/stores/workspace.svelte.js");
  panel = await import("./panel.svelte.js");
  await events.startEvents();
  h.routes.set("GET config", { options: {}, models: {} });
  h.routes.set("GET providers", []);
  h.routes.set("GET /v1/limits", {
    clis: [reading("claude-code", 10), reading("claude-code", 60, "claude-2"), reading("codex-cli", 80)],
  });
  await settle();
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("the meters follow the shown chat's model after a change", () => {
  it("a sub-agent's meters follow its own account and later fallback events", async () => {
    h.routes.set("GET agent", agent());
    await workspace.loadAgent();
    workspace.ws.providers = [{ id: "claude-code", type: "claude-code", models: [{ id: "opus" }] }];
    await limits.loadLimits();
    const { sessions } = await import("../../lib/stores/sessions.svelte.js");
    const { helperChats, startHelperChats } = await import("../../lib/stores/helperchats.svelte.js");
    sessions.currentId = "child";
    helperChats.byId.child = { id: "child", parent: "parent", cli: "claude", model: "opus", account: "claude-2", running: true };
    startHelperChats();
    expect(fiveHourLeft(panel.meterNow().meters)).toBe(40);
    await deliver(ev("helper", "updated", { child_session_id: "child", status: "running", cli: "claude", model: "opus", account: "" }));
    expect(fiveHourLeft(panel.meterNow().meters)).toBe(90);
  });
  // A fallback saves the new model on the chat (every chat owns its model,
  // owner 2026-10-24); the chat's update event carries it.
  async function showChat(provider, account = "") {
    const { sessions } = await import("../../lib/stores/sessions.svelte.js");
    h.routes.set("GET agent", agent());
    await workspace.loadAgent();
    await workspace.loadConfig();
    await workspace.loadProviders();
    await limits.loadLimits();
    await deliver(ev("session", "updated", chat(provider, account)));
    sessions.currentId = "c";
  }
  const chat = (provider, account = "") => ({ id: "c", title: "Chat", updated_at: 1, model: { provider, model: "opus", account } });

  it("a fallback to another provider shows that provider's usage", async () => {
    await showChat("claude-code");
    expect(fiveHourLeft(panel.meterNow().meters)).toBe(90);

    await deliver(ev("session", "updated", chat("codex-cli")));
    expect(fiveHourLeft(panel.meterNow().meters)).toBe(20);
  });

  it("a fallback to another account of the same provider shows that account's usage", async () => {
    await showChat("claude-code");
    expect(fiveHourLeft(panel.meterNow().meters)).toBe(90);

    await deliver(ev("session", "updated", chat("claude-code", "claude-2")));
    expect(fiveHourLeft(panel.meterNow().meters)).toBe(40);
  });

  it("an OpenCode Go account with weekly and monthly windows draws one meter per window", async () => {
    h.routes.set("GET config", { options: { tui: { composer_footer: ["model", "settings", "context", "limit_5h", "limit_weekly", "resets"] } }, models: {} });
    h.routes.set("GET providers", [{ id: "opencode-cli", name: "OpenCode Go", type: "opencode-cli", models: [{ id: "opencode-go/deepseek-v4.1-flash" }] }]);
    h.routes.set("GET /v1/limits", {
      clis: [
        {
          kind: "opencode-cli",
          account: "",
          state: "ready",
          read_at: "2026-10-24T10:00:00Z",
          windows: [
            { name: "5h", used: 52, resets_at: "2099-01-01T00:00:00Z" },
            { name: "Weekly", used: 22, resets_at: "2099-01-01T00:00:00Z" },
            { name: "Monthly", used: 11, resets_at: "2099-01-01T00:00:00Z" },
          ],
        },
      ],
    });
    h.routes.set("GET agent", agent());
    await workspace.loadConfig();
    await workspace.loadProviders();
    await workspace.loadAgent();
    await limits.loadLimits();
    const { sessions } = await import("../../lib/stores/sessions.svelte.js");
    sessions.currentId = "chat-opencode";
    sessions.byId["chat-opencode"] = { id: "chat-opencode", model: { provider: "opencode-cli", model: "opencode-go/deepseek-v4.1-flash" } };
    const meters = panel.meterNow().meters;
    expect(meters.map((m) => m.id)).toEqual(["context", "limit_5h", "limit_weekly", "limit_weekly:Monthly"]);
    expect(new Set(meters.map((m) => m.id)).size).toBe(meters.length);
  });

  it("Totals flips a reset window back to 100% without switching chats", async () => {
    vi.useFakeTimers();
    const svelte = await import("svelte");
    let mounted;
    try {
      vi.setSystemTime(Date.parse("2026-10-22T10:00:00Z"));
      const { accountMeters } = await import("../../lib/stores/accountmeters.svelte.js");
      const { fallback } = await import("../../lib/fallback/store.svelte.js");
      const AccountMeters = (await import("./AccountMeters.svelte")).default;

      accountMeters.totalsOn = true;
      accountMeters.on = false;
      fallback.loaded = true;
      fallback.accounts = [{ id: "", kind: "claude-code", name: "Main", signed_in: true }];
      limits.applyLimits({
        kind: "claude-code",
        account: "",
        state: "ready",
        read_at: "2026-10-22T09:59:00Z",
        windows: [{ name: "5h", used: 60, resets_at: "2026-10-22T10:00:20Z" }],
      });

      mounted = svelte.mount(AccountMeters, { target: document.body });
      svelte.flushSync();
      const totalRow = () => document.body.querySelector('[data-provider-total="claude-code"]');
      expect(totalRow()?.textContent).toContain("40%");

      vi.advanceTimersByTime(30_000);
      svelte.flushSync();
      expect(totalRow()?.textContent).toContain("100%");
    } finally {
      if (mounted) svelte.unmount(mounted);
      vi.useRealTimers();
    }
  });

  it("hides big usage limit meters when Totals and hideTopLimits are both on, keeping Context and Cost", async () => {
    const svelte = await import("svelte");
    const { accountMeters } = await import("../../lib/stores/accountmeters.svelte.js");
    const Meters = (await import("./Meters.svelte")).default;
    const prevRect = Range.prototype.getBoundingClientRect;
    const prevRO = globalThis.ResizeObserver;
    Range.prototype.getBoundingClientRect = () => ({ width: 0, height: 0, top: 0, left: 0, bottom: 0, right: 0 });
    globalThis.ResizeObserver = class {
      observe() {}
      disconnect() {}
    };
    let mounted;
    try {
      await showChat("claude-code");
      accountMeters.totalsOn = true;
      accountMeters.hideTopLimits = false;
      mounted = svelte.mount(Meters, { target: document.body });
      svelte.flushSync();

      const meterIds = () => [...document.body.querySelectorAll("[data-meter]")].map((el) => el.getAttribute("data-meter"));
      expect(meterIds()).toEqual(["context", "limit_5h"]);

      accountMeters.hideTopLimits = true;
      svelte.flushSync();
      expect(meterIds()).toEqual(["context"]);

      // Turning Totals off brings the big usage limit meters right back.
      accountMeters.totalsOn = false;
      svelte.flushSync();
      expect(meterIds()).toEqual(["context", "limit_5h"]);

      // Pay-per-use API chats still show Cost alongside Context when both switches are on.
      accountMeters.totalsOn = true;
      await deliver(ev("session", "updated", { id: "c", title: "Chat", updated_at: 2, cost: 0.42, model: { provider: "anthropic", model: "claude-opus-5-5" } }));
      svelte.flushSync();
      expect(meterIds()).toEqual(["context", "cost"]);
    } finally {
      if (mounted) svelte.unmount(mounted);
      Range.prototype.getBoundingClientRect = prevRect;
      globalThis.ResizeObserver = prevRO;
      accountMeters.totalsOn = false;
      accountMeters.hideTopLimits = false;
    }
  });
});
