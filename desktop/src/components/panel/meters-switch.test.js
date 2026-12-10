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

  it.each(["claude-code", "codex-cli"])("shows exact %s five-hour usage until its week runs out", async (kind) => {
    const limited = "second";
    await showChat(kind, limited);
    const svelte = await import("svelte");
    const { accountMeters } = await import("../../lib/stores/accountmeters.svelte.js");
    const { fallback } = await import("../../lib/fallback/store.svelte.js");
    const AccountMeters = (await import("./AccountMeters.svelte")).default;
    vi.useFakeTimers();
    let mounted;
    try {
      vi.setSystemTime(new Date("2026-12-06T10:00:00Z"));
      accountMeters.on = true;
      accountMeters.totalsOn = true;
      fallback.loaded = true;
      fallback.accounts = ["", limited].map((id) => ({ id, kind, signed_in: true }));
      const updateUsage = (account, readAt, sessionUsed, weekUsed) => limits.applyLimits({
        kind, account, state: "ready", read_at: readAt,
        windows: [
          { name: "5h", used: sessionUsed, resets_at: account ? "2026-12-06T10:00:20Z" : "2026-12-06T12:00:00Z" },
          { name: "Weekly", used: weekUsed, resets_at: "2026-12-06T10:00:50Z" },
          ...(kind === "claude-code" ? [{ name: "Weekly Sonnet", used: 100 }] : []),
        ],
      });
      updateUsage("", "2026-12-06T09:50:00Z", 20, 40);
      updateUsage(limited, "2026-12-06T09:50:00Z", 5, 10);
      // An uneven step between polls (+1% 5h, +6% Weekly) must keep the reported 94% left.
      updateUsage(limited, "2026-12-06T09:55:00Z", 6, 16);

      mounted = svelte.mount(AccountMeters, { target: document.body });
      svelte.flushSync();
      const fiveHour = '[data-usage-span="5h"]';
      const row = () => document.querySelector(`[data-kind="${kind}"] [data-account="${limited}"] ${fiveHour}`)?.textContent;
      const total = () => document.querySelector(`[data-provider-total="${kind}"] ${fiveHour}`)?.textContent;
      const top = () => panel.meterNow().meters.find((meter) => meter.id === "limit_5h");
      expect(row()).toMatch(/\b94%/);
      expect(row()).not.toContain("~");
      expect(total()).toMatch(/\b174%/);
      expect(top()?.left).toBe(94);

      updateUsage(limited, "2026-12-06T09:59:00Z", 6, 100);
      svelte.flushSync();
      expect(row()).toMatch(/\b0%/);
      expect(total()).toMatch(/80%$/);
      expect(top()?.left).toBe(0);
      accountMeters.hideTopLimits = true;
      expect(top()?.left).toBe(40);

      vi.advanceTimersByTime(30_000);
      svelte.flushSync();
      expect(top()?.left).toBe(40);
      expect(total()).toMatch(/80%$/);
      vi.advanceTimersByTime(30_000);
      svelte.flushSync();
      expect(top()?.left).toBe(90);
      expect(total()).toMatch(/180%$/);
    } finally {
      if (mounted) svelte.unmount(mounted);
      vi.useRealTimers();
    }
  });

  it("caps the five-hour allowance for Antigravity models sharing the exhausted budget", async () => {
    const kind = "agy-cli";
    const now = Date.parse("2026-12-06T10:00:00Z");
    await showChat(kind);
    const { sessions } = await import("../../lib/stores/sessions.svelte.js");
    const { accountGroups, providerTotals } = await import("../../lib/stores/accountmeters.svelte.js");
    limits.applyLimits({
      kind, state: "ready", read_at: "2026-12-06T09:55:00Z",
      windows: [
        { name: "5h", used: 66, model: "Gemini" },
        { name: "Weekly", used: 40, model: "Gemini" },
        { name: "Weekly", used: 100, model: "Gemini 4 Argon" },
        { name: "5h", used: 20, model: "Claude Opus" },
        { name: "Weekly", used: 100, model: "Claude Opus" },
      ],
    });
    const inputs = { byKind: limits.limits.byKind, now };
    const [agy] = accountGroups(inputs);
    const [total] = providerTotals(inputs);
    expect(agy.rows[0].parts[0].left).toBe(34);
    expect(agy.rows[0].families.find(({ name }) => name === "Claude")?.parts[0]?.left).toBe(0);
    expect(total.parts[0].left).toBe(34);

    const select = (model) => { sessions.byId.c = { ...chat(kind), model: { provider: kind, model } }; };
    select("gemini-4-argon-high");
    expect(fiveHourLeft(panel.meterNow(now).meters)).toBe(0);
    select("gemini-4-hydrogen-high");
    expect(fiveHourLeft(panel.meterNow(now).meters)).toBe(34);
  });

  it("caps shorter OpenCode Go allowances when either longer budget runs out", async () => {
    const kind = "opencode-cli";
    await showChat(kind);
    const weekReset = "2026-12-06T11:00:00Z";
    const monthReset = "2026-12-06T11:59:00Z";
    const updateUsage = (readAt, weekUsed, weeklyReset, monthUsed) => limits.applyLimits({
      kind, state: "ready", read_at: readAt,
      windows: [
        { name: "5h", used: 40, resets_at: "2026-12-06T12:00:00Z" },
        { name: "Weekly", used: weekUsed, resets_at: weeklyReset },
        { name: "Monthly", used: monthUsed, resets_at: monthReset },
      ],
    });
    const remaining = (time) => Object.fromEntries(panel.meterNow(Date.parse(time)).meters
      .filter(({ id }) => id.startsWith("limit_")).map(({ id, left }) => [id, left]));
    updateUsage("2026-12-06T09:55:00Z", 100, weekReset, 10);
    expect(remaining("2026-12-06T10:00:00Z")).toEqual({ limit_5h: 0, limit_weekly: 0, "limit_weekly:Monthly": 90 });
    expect(remaining(weekReset)).toEqual({ limit_5h: 60, limit_weekly: 100, "limit_weekly:Monthly": 90 });

    updateUsage("2026-12-06T11:55:00Z", 30, "2026-12-13T11:00:00Z", 100);
    expect(remaining("2026-12-06T11:56:00Z")).toEqual({ limit_5h: 0, limit_weekly: 0, "limit_weekly:Monthly": 0 });
    expect(remaining(monthReset)).toEqual({ limit_5h: 60, limit_weekly: 70, "limit_weekly:Monthly": 100 });
  });

  it("shows combined top-right totals with (TOTAL) and 'more in' independently of the Totals box", async () => {
    vi.useFakeTimers();
    const svelte = await import("svelte");
    const { accountMeters } = await import("../../lib/stores/accountmeters.svelte.js");
    const { fallback } = await import("../../lib/fallback/store.svelte.js");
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
      const now = Date.parse("2026-12-06T10:00:00Z");
      vi.setSystemTime(now);
      h.routes.set("GET config", {
        options: { tui: { composer_footer: ["context", "limit_5h", "limit_weekly", "resets"] } },
        models: {},
      });
      h.routes.set("GET providers", [
        { id: "agy-cli", name: "AGY", type: "agy-cli", models: [{ id: "gemini-4-neon-xhigh" }, { id: "claude-opus-5-5-high" }] },
      ]);
      // Account 1 is at 100% left (0% used) with the soonest reset (10m) — must
      // be ignored for "more in". Account 2 is partly used (40% used = 60% left,
      // resets in 45m). Account 3 is empty (100% used = 0% left, resets in 2h).
      // Summed 5h for Gemini = 100 + 60 + 0 = 160% left, more in 45m; its bar
      // keeps to the share of everything the three accounts have (53%).
      // The Claude group has 100 + 0 + 50 = 150% left on Weekly.
      h.routes.set("GET /v1/limits", {
        clis: [
          {
            kind: "agy-cli",
            account: "",
            state: "ready",
            read_at: "2026-12-06T09:59:00Z",
            windows: [
              { name: "5h", model: "Gemini 4 Neon", used: 0, resets_at: "2026-12-06T10:10:00Z" },
              { name: "Weekly", model: "Gemini 4 Neon", used: 0, resets_at: "2026-12-07T10:00:00Z" },
              { name: "Weekly", model: "claude 5.5", used: 0, resets_at: "2026-12-08T10:00:00Z" },
            ],
          },
          {
            kind: "agy-cli",
            account: "agy-2",
            state: "ready",
            read_at: "2026-12-06T09:59:00Z",
            windows: [
              { name: "5h", model: "Gemini 4 Neon", used: 40, resets_at: "2026-12-06T10:45:00Z" },
              { name: "Weekly", model: "Gemini 4 Neon", used: 60, resets_at: "2026-12-09T10:00:00Z" },
              { name: "Weekly", model: "claude 5.5", used: 100, resets_at: "2026-12-07T12:00:00Z" },
            ],
          },
          {
            kind: "agy-cli",
            account: "agy-3",
            state: "ready",
            read_at: "2026-12-06T09:59:00Z",
            windows: [
              { name: "5h", model: "Gemini 4 Neon", used: 100, resets_at: "2026-12-06T12:00:00Z" },
              { name: "Weekly", model: "Gemini 4 Neon", used: 30, resets_at: "2026-12-08T10:00:00Z" },
              { name: "Weekly", model: "claude 5.5", used: 50, resets_at: "2026-12-09T10:00:00Z" },
            ],
          },
        ],
      });
      fallback.loaded = true;
      fallback.accounts = [
        { id: "", kind: "agy-cli", name: "A1", signed_in: true },
        { id: "agy-2", kind: "agy-cli", name: "A2", signed_in: true },
        { id: "agy-3", kind: "agy-cli", name: "A3", signed_in: true },
      ];
      const { sessions } = await import("../../lib/stores/sessions.svelte.js");
      h.routes.set("GET agent", agent());
      await workspace.loadAgent();
      await workspace.loadConfig();
      await workspace.loadProviders();
      await limits.loadLimits();
      sessions.byId.c = { id: "c", title: "Chat", updated_at: 1, model: { provider: "agy-cli", model: "gemini-4-neon-xhigh", account: "" } };
      sessions.currentId = "c";

      // Works even when the lower Totals box (totalsOn) is off.
      accountMeters.totalsOn = false;
      accountMeters.hideTopLimits = true;
      mounted = svelte.mount(Meters, { target: document.body });
      svelte.flushSync();

      const cell = (id) => document.body.querySelector(`[data-meter="${id}"]`);
      expect(cell("limit_5h")?.querySelector(".label")?.textContent?.trim()).toBe("5H (TOTAL)");
      expect(cell("limit_5h")?.querySelector(".value")?.textContent).toContain("160% left");
      expect(cell("limit_5h")?.querySelector(".resets")?.textContent?.trim()).toBe("more in 45m");
      expect(cell("limit_weekly")?.querySelector(".label")?.textContent?.trim()).toBe("WEEK (TOTAL)");
      expect(cell("limit_weekly")?.querySelector(".value")?.textContent).toContain("210% left");
      expect(cell("limit_weekly")?.querySelector(".resets")?.textContent?.trim()).toBe("more in 2d0h");

      // Switching the chat to AGY Claude totals the Claude group, not Gemini.
      sessions.byId.c = { id: "c", title: "Chat", updated_at: 2, model: { provider: "agy-cli", model: "claude-opus-5-5-high", account: "" } };
      svelte.flushSync();
      expect(cell("limit_weekly")?.querySelector(".value")?.textContent).toContain("150% left");
      expect(cell("limit_weekly")?.querySelector(".resets")?.textContent?.trim()).toBe("more in 1d2h");

      // Turning the top-right switch off returns to the active account's single meter.
      accountMeters.hideTopLimits = false;
      svelte.flushSync();
      expect(cell("limit_weekly")?.querySelector(".label")?.textContent?.trim()).toBe("WEEK");
      expect(cell("limit_weekly")?.querySelector(".value")?.textContent).toContain("100% left");
      expect(cell("limit_weekly")?.querySelector(".resets")?.textContent?.trim()).toBe("resets 2d0h");

      // Pay-per-use API chats still show Cost alongside Context when enabled.
      accountMeters.hideTopLimits = true;
      sessions.byId.c = { id: "c", title: "Chat", updated_at: 3, cost: 0.42, model: { provider: "anthropic", model: "claude-opus-5-5" } };
      svelte.flushSync();
      const meterIds = [...document.body.querySelectorAll("[data-meter]")].map((el) => el.getAttribute("data-meter"));
      expect(meterIds).toEqual(["context", "cost"]);
    } finally {
      if (mounted) svelte.unmount(mounted);
      Range.prototype.getBoundingClientRect = prevRect;
      globalThis.ResizeObserver = prevRO;
      accountMeters.totalsOn = false;
      accountMeters.hideTopLimits = false;
      vi.useRealTimers();
    }
  });
});
