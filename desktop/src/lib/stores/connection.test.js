import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

// The real event loop (events.js) with fake Tauri calls (see prompts.test.js),
// plus app_info, engine_open and engine_retry.
const h = vi.hoisted(() => ({
  routes: new Map(),
  calls: [],
  entries: [],
  ring: null,
  current: [],
  notices: [],
  info: null,
  open: null,
  retries: 0,
  storage: {},
  opened: [],
  shown: [],
  left: [],
  showFail: null,
  leaveFail: null,
}));

vi.mock("@tauri-apps/api/webviewWindow", () => ({
  getCurrentWebviewWindow: () => ({
    listen: async (_name, fn) => {
      h.ring = fn;
      return () => {};
    },
  }),
}));

vi.mock("../engine/commands.js", () => ({
  api: async (method, path, query, body, callId, dir) => {
    h.calls.push({ method, path, query, body, callId, dir });
    const route = h.routes.get(`${method} ${path}`);
    if (typeof route === "function") return route({ query, body, callId, dir });
    if (route !== undefined) return route;
    if (method === "GET") return Promise.reject({ code: "not_found", message: `no answer for GET ${path}` });
    return null;
  },
  api_abort: async () => true,
  engine_set_current_session: async (sid) => {
    h.current.push(sid);
    return null;
  },
  events_take: async () => h.entries.splice(0),
  app_info: async () => h.info,
  engine_open: async (cwd) => h.open(cwd),
  engine_open_folder: async (cwd) => {
    h.opened.push(cwd);
    return opened({ cwd, client_id: `client-${cwd}`, workspace: { id: `ws-${cwd}`, path: cwd } });
  },
  engine_show_folder: async (cwd) => {
    if (h.showFail) throw h.showFail;
    h.shown.push(cwd);
    return opened({ cwd, client_id: `client-${cwd}`, workspace: { id: `ws-${cwd}`, path: cwd } });
  },
  engine_leave_folder: async (cwd) => {
    if (h.leaveFail) throw h.leaveFail;
    h.left.push(cwd);
    return null;
  },
  engine_retry: async () => {
    h.retries += 1;
    return null;
  },
  lastClipboardWrite: () => null,
}));

const tick = () => new Promise((resolve) => setTimeout(resolve, 0));
async function settle(rounds = 10) {
  for (let i = 0; i < rounds; i += 1) await tick();
}
async function deliver(...entries) {
  h.entries.push(...entries);
  h.ring?.();
  await settle();
}
const ev = (type, event, payload) => ({ kind: "event", type, event, payload });

let C;
let S;
let W;
let L;
let probe;

const workspace = (extra = {}) => ({ id: "ws-1", path: "/tmp/home/proj", yolo: true, data_dir: "/tmp/home/proj/.crush", version: "v0.70.0", ...extra });
const opened = (extra = {}) => ({
  client_id: "client-1",
  workspace: workspace(extra.workspace),
  engine: { address: "unix:///run/crush.sock", socket: "/run/crush.sock", protocol: 1, version: "v0.70.0", pid: 42, data_dir: "/tmp/home/proj/.crush", started: true },
  version: { version: "v0.70.0", protocol: 1 },
  cwd: "/tmp/home/proj",
  ...extra,
  ...(extra.workspace ? { workspace: workspace(extra.workspace) } : {}),
});

beforeEach(async () => {
  vi.resetModules();
  h.routes.clear();
  h.calls.length = 0;
  h.entries.length = 0;
  h.ring = null;
  h.current.length = 0;
  h.notices.length = 0;
  h.retries = 0;
  h.storage = {};
  h.opened.length = 0;
  h.shown.length = 0;
  h.left.length = 0;
  h.showFail = null;
  h.leaveFail = null;
  h.info = { version: "0.1.0", probe: false, fixture: false, cwd: "/tmp/home/proj", session: "", continue_last: false, ui_debug: false, platform: "linux" };
  h.open = async () => opened();
  vi.stubGlobal("requestAnimationFrame", (fn) => setTimeout(() => fn(0), 0));
  vi.stubGlobal("localStorage", {
    getItem: (key) => h.storage[key] ?? null,
    setItem: (key, value) => {
      h.storage[key] = value;
    },
    addEventListener: () => {},
  });
  vi.doMock("./ui.svelte.js", async (importOriginal) => {
    const real = await importOriginal();
    return {
      ...real,
      notify: (kind, text, ...rest) => {
        h.notices.push({ kind, text });
        return real.notify(kind, text, ...rest);
      },
    };
  });
  const events = await import("../engine/events.js");
  C = await import("./connection.svelte.js");
  S = await import("./sessions.svelte.js");
  W = await import("./workspace.svelte.js");
  L = await import("./limits.svelte.js");
  probe = await import("../probe.js");
  await events.startEvents();
  await settle();
});

afterEach(() => {
  W.stopWorkspace();
  L.stopLimitsPoll();
  vi.unstubAllGlobals();
});

describe("joining (1.2.6, 2.9)", () => {
  it("app_info, then engine_open(cwd), then the stores load (START-007)", async () => {
    let asked = "";
    h.open = async (cwd) => {
      asked = cwd;
      return opened();
    };
    h.routes.set("GET sessions", [{ id: "s1", title: "One", updated_at: 3 }]);
    h.routes.set("GET skills", [{ name: "crush-config" }]);
    h.routes.set("GET /v1/limits", { clis: [{ kind: "claude-code", state: "ready", read_at: "2026-10-18T10:44:00Z", windows: [] }] });
    h.routes.set("GET git/branch", { branch: "main" });
    // config, agent, providers, LSPs and MCP states fail: each fails alone.
    expect(await C.start()).toBe(true);
    expect(asked).toBe("/tmp/home/proj");
    expect(C.conn.state).toBe("connected");
    expect(C.conn.clientId).toBe("client-1");
    expect(C.conn.project).toEqual({ cwd: "/tmp/home/proj", path: "/tmp/home/proj", dataDir: "/tmp/home/proj/.crush", name: "proj" });
    expect(S.sessions.loaded).toBe(true);
    expect(S.sessions.order).toEqual(["s1"]);
    expect(W.ws.skills).toEqual([{ name: "crush-config" }]);
    expect(W.ws.branch).toBe("main");
    expect(L.limits.byKind["claude-code"].state).toBe("ready");
    expect(h.notices).toEqual([]);
  });

  it("start runs once", async () => {
    const open = vi.fn(async () => opened());
    h.open = open;
    await Promise.all([C.start(), C.start()]);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it("keeps the workspace as Rust gave it", async () => {
    await C.start();
    expect(C.conn.workspace).toEqual(workspace());
    expect(Object.keys(C.conn.workspace)).not.toContain("env");
  });

  it("a join that fails leaves the error for the gate, and Try again joins again", async () => {
    h.open = async () => Promise.reject({ code: "crush_too_old", message: "Crush Desktop needs crush v0.70 or newer." });
    expect(await C.start()).toBe(false);
    expect(C.conn.state).toBe("failed");
    expect(C.conn.error).toEqual({ code: "crush_too_old", message: "Crush Desktop needs crush v0.70 or newer." });
    expect(h.notices).toEqual([]); // the gate shows it, not a notice
    h.open = async () => opened();
    expect(await C.retry()).toBe(true);
    expect(C.conn.state).toBe("connected");
    expect(C.conn.error).toBeNull();
    expect(h.retries).toBe(0);
  });

  it("is slow only after 400 ms of connecting", async () => {
    vi.useFakeTimers();
    try {
      let finish;
      h.open = () => new Promise((resolve) => (finish = resolve));
      const started = C.start();
      // Pretend time, so the exact edge costs nothing and cannot wobble.
      await vi.advanceTimersByTimeAsync(399);
      expect(C.conn.state).toBe("connecting");
      expect(C.conn.slow).toBe(false);
      await vi.advanceTimersByTimeAsync(2);
      expect(C.conn.slow).toBe(true);
      finish(opened());
      await vi.advanceTimersByTimeAsync(0);
      await started;
      expect(C.conn.slow).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  it("-s and -C reach the chat list (START-006)", async () => {
    h.info = { ...h.info, continue_last: true };
    h.routes.set("GET sessions", [{ id: "s2", title: "Newest", updated_at: 9 }, { id: "s1", title: "Older", updated_at: 1 }]);
    h.routes.set("GET sessions/s2", { id: "s2", title: "Newest", updated_at: 9 });
    h.routes.set("GET sessions/s2/history", []);
    h.routes.set("GET sessions/s2/messages", []);
    await C.start();
    await settle();
    expect(C.conn.launch).toEqual({ session: "", continueLast: true });
    expect(S.sessions.currentId).toBe("s2");
  });
});

describe("the 5.2 notices (engine-design.md:545-550)", () => {
  it("a folder that differs from the one asked for", async () => {
    h.info = { ...h.info, cwd: "/tmp/home/proj/sub" };
    h.open = async () => opened({ cwd: "/tmp/home/proj/sub" });
    await C.start();
    expect(h.notices.map((n) => n.kind)).toEqual(["info"]);
    expect(h.notices[0].text).toContain("/tmp/home/proj");
    expect(C.conn.project.cwd).toBe("/tmp/home/proj/sub");
    expect(C.conn.project.path).toBe("/tmp/home/proj");
  });

});

describe("losing the engine (SIDE-030)", () => {
  let joinNotices = [];
  beforeEach(async () => {
    await C.start();
    // Rust's first connected event (resync false) follows the join's answer.
    await deliver(ev("connection", "updated", { state: "connected", attempt: 0, resync: false, fresh_engine: false }));
    joinNotices = [...h.notices];
    h.notices.length = 0;
  });

  it("reconnecting, then reconnected, then the shown chat reloads", async () => {
    S.upsertSession({ id: "s1", title: "One", updated_at: 1 });
    h.routes.set("GET sessions/s1", { id: "s1", title: "One", updated_at: 1 });
    h.routes.set("GET sessions/s1/history", []);
    h.routes.set("GET sessions/s1/messages", []);
    await S.openChat("s1");
    await deliver(ev("connection", "updated", { state: "reconnecting", attempt: 1 }));
    expect(C.conn.state).toBe("reconnecting");
    expect(h.notices.map((n) => n.kind)).toEqual(["warn"]);
    const reads = () => h.calls.filter((c) => c.path === "sessions/s1/messages").length;
    const before = reads();
    h.routes.set("GET sessions", [{ id: "s1", title: "One", updated_at: 1 }]);
    await deliver(ev("connection", "updated", { state: "connected", attempt: 0, resync: true, fresh_engine: true, workspace: workspace({ id: "ws-2" }) }));
    expect(C.conn.state).toBe("connected");
    expect(C.conn.freshEngine).toBe(true);
    expect(C.conn.workspace.id).toBe("ws-2");
    expect(h.notices.at(-1).kind).toBe("success");
    expect(reads()).toBe(before + 1);
  });

  it("a chat that was opening is opened again", async () => {
    S.upsertSession({ id: "s1", title: "One", updated_at: 1 });
    let fail;
    h.routes.set("GET sessions/s1", { id: "s1", title: "One", updated_at: 1 });
    h.routes.set("GET sessions/s1/history", []);
    h.routes.set("GET sessions/s1/messages", () => new Promise((_resolve, reject) => (fail = reject)));
    S.openChat("s1");
    await settle();
    h.routes.set("GET sessions", [{ id: "s1", title: "One", updated_at: 1 }]);
    h.routes.set("GET sessions/s1/messages", []);
    await deliver(ev("connection", "updated", { state: "reconnecting", attempt: 1 }), ev("connection", "updated", { state: "connected", resync: true }));
    fail({ code: "transport", message: "socket closed" }); // the first read died with the old connection
    await settle();
    expect(S.sessions.currentId).toBe("s1");
    expect(h.calls.filter((c) => c.path === "sessions/s1/messages")).toHaveLength(2);
  });

  it("failed: the error notice for a minute with Try again, which asks Rust to reconnect", async () => {
    await deliver(ev("connection", "updated", { state: "failed", attempt: 3, error: { code: "engine_unavailable", message: "ensure failed" } }));
    expect(C.conn.state).toBe("failed");
    expect(C.conn.error).toEqual({ code: "engine_unavailable", message: "ensure failed" });
    expect(h.notices.map((n) => n.kind)).toEqual(["error"]);
    const { ui } = await import("./ui.svelte.js");
    expect(ui.notice.action).toBeTruthy();
    await ui.notice.action.run();
    expect(h.retries).toBe(1);
  });

  it("the first connected event shows no notice", async () => {
    expect(joinNotices).toEqual([]);
    expect(C.conn.notices).toEqual([]);
  });

  // Rust sends this connected event when the window shows another folder
  // (connection.rs:958-964): no link dropped, the page just reads the folder it
  // shows again, so there is nothing to reconnect to.
  it("showing another folder is no reconnection: no notice, the chat reads again", async () => {
    S.upsertSession({ id: "s1", title: "One", updated_at: 1 });
    h.routes.set("GET sessions", [{ id: "s1", title: "One", updated_at: 1 }]);
    h.routes.set("GET sessions/s1", { id: "s1", title: "One", updated_at: 1 });
    h.routes.set("GET sessions/s1/history", []);
    h.routes.set("GET sessions/s1/messages", []);
    await S.openChat("s1");
    const reads = () => h.calls.filter((c) => c.path === "sessions/s1/messages").length;
    const before = reads();
    await deliver(ev("connection", "updated", {
      state: "connected",
      attempt: 0,
      resync: true,
      fresh_engine: false,
      workspace: workspace({ id: "ws-other", path: "/tmp/home/other" }),
    }));
    expect(C.conn.state).toBe("connected");
    expect(h.notices).toEqual([]);
    expect(reads()).toBe(before + 1);
  });
});

it("the limits poll runs while connected and asks only while the shown chat is idle (SIDE-007)", async () => {
  vi.useFakeTimers({ now: Date.parse("2026-10-18T10:50:00Z") });
  const flush = async () => {
    for (let i = 0; i < 10; i += 1) await vi.advanceTimersByTimeAsync(0);
  };
  const send = async (...entries) => {
    h.entries.push(...entries);
    h.ring?.();
    await flush();
  };
  const minutes = (n) => vi.advanceTimersByTimeAsync(n * 60_000);
  const asks = () => h.calls.filter((c) => c.method === "POST" && c.path === "/v1/limits/claude-code/refresh").length;
  try {
    h.routes.set("GET /v1/limits", { clis: [{ kind: "claude-code", state: "ready", read_at: "2026-10-18T10:40:00Z", windows: [] }] });
    h.routes.set("GET agent", { is_ready: true, is_busy: false });
    await C.start();
    await flush();
    // The shown chat's provider (live/helpers startWatches feeds it).
    L.agentProviderChanged("claude-code");
    expect(asks()).toBe(1); // the provider's first read
    await minutes(3); // 10:53
    expect(asks()).toBe(2);
    await send(ev("connection", "updated", { state: "reconnecting", attempt: 1 }));
    await minutes(10); // stopped while not connected
    expect(asks()).toBe(2);
    await send(ev("connection", "updated", { state: "connected", attempt: 0, resync: true }));
    S.sessions.currentId = "s1";
    S.sessions.live.s1 = true; // the shown chat runs
    await minutes(5);
    expect(asks()).toBe(2);
    delete S.sessions.live.s1;
    await minutes(1);
    expect(asks()).toBe(3);
  } finally {
    L.stopLimitsPoll();
    W.stopWorkspace();
    vi.useRealTimers();
  }
});

it("the probe's connection section has the pinned fields (1.9)", async () => {
  // probeSection only registers; read it the way probe.js's report does.
  const sections = [];
  const real = probe.probeSection;
  expect(typeof real).toBe("function");
  vi.resetModules();
  vi.doMock("../probe.js", () => ({ probeSection: (name, light) => sections.push({ name, light }) }));
  const fresh = await import("./connection.svelte.js");
  const section = sections.find((s) => s.name === "connection");
  fresh.conn.state = "connected";
  fresh.conn.clientId = "client-1";
  fresh.conn.workspace = workspace();
  fresh.conn.version = { version: "v0.70.0", protocol: 1 };
  fresh.conn.notices = [{ kind: "info", text: "hello", at: 1 }];
  expect(section.light()).toEqual({
    state: "connected",
    attempt: 0,
    error: null,
    workspace_id: "ws-1",
    client_id: "client-1",
    folders: [],
    engine_version: "v0.70.0",
    fresh_engine: false,
    engine: { socket: "", pid: 0 },
    notices: [{ kind: "info", text: "hello" }],
  });
  vi.doUnmock("../probe.js");
});

it("the probe's engine is the last connected event's socket and pid (1.9)", async () => {
  const sections = [];
  vi.resetModules();
  vi.doMock("../probe.js", () => ({ probeSection: (name, light) => sections.push({ name, light }) }));
  const events = await import("../engine/events.js");
  await import("./connection.svelte.js");
  await events.startEvents();
  await settle();
  const engine = () => sections.find((s) => s.name === "connection").light().engine;
  const ensured = (pid) => ({ address: "unix:///run/crush.sock", socket: "/run/crush.sock", protocol: 1, version: "v0.70.0", pid, data_dir: "/d", started: true });
  expect(engine()).toEqual({ socket: "", pid: 0 });
  await deliver(ev("connection", "updated", { state: "connected", attempt: 0, resync: false, fresh_engine: false, engine: ensured(42) }));
  expect(engine()).toEqual({ socket: "/run/crush.sock", pid: 42 });
  await deliver(ev("connection", "updated", { state: "reconnecting", attempt: 1 }));
  expect(engine()).toEqual({ socket: "/run/crush.sock", pid: 42 });
  // A new engine after a restart: same socket, another pid.
  await deliver(ev("connection", "updated", { state: "connected", attempt: 1, resync: true, fresh_engine: true, engine: ensured(77) }));
  expect(engine()).toEqual({ socket: "/run/crush.sock", pid: 77 });
  vi.doUnmock("../probe.js");
});

describe("several folders at once (owner, 2026-10-22)", () => {
  it("showing another folder costs no engine restart", async () => {
    await C.start();
    expect(C.conn.state).toBe("connected");
    h.entries.length = 0;
    expect(await C.switchFolder("/tmp/home/other")).toBe(true);
    await settle();
    expect(h.shown).toEqual(["/tmp/home/other"]);
    expect(C.conn.project.cwd).toBe("/tmp/home/other");
    expect(C.conn.project.name).toBe("other");
    expect(C.conn.state).toBe("connected");
    expect(C.inFolder("/tmp/home/other")).toBe(true);
    expect(C.joinedFolder("/tmp/home/other")).toBe(true);
    // Nothing left: no project_enter, no join, no failed gate.
    expect(C.conn.error).toBeNull();
    expect(h.notices).toEqual([]);
  });

  it("does not eagerly join unvisited sidebar folders on startup", async () => {
    (await import("./listfolders.svelte.js")).keepFolders(["/tmp/home/proj", "/tmp/home/two", "/tmp/home/three"]);
    await C.start();
    await settle();
    expect(h.opened).toEqual([]);
    expect(C.joinedFolder("/tmp/home/proj")).toBe(true);
    expect(C.joinedFolder("/tmp/home/two")).toBe(false);
    expect(C.joinedFolder("/tmp/home/three")).toBe(false);
  });

  it("keeps only the 2 most recently shown folders warm and leaves older ones", async () => {
    await C.start();
    await settle();
    expect(await C.switchFolder("/tmp/home/two")).toBe(true);
    await settle();
    // Both the first and second folders stay warm.
    expect(C.joinedFolder("/tmp/home/proj")).toBe(true);
    expect(C.joinedFolder("/tmp/home/two")).toBe(true);
    expect(h.left).toEqual([]);

    // Showing a third folder evicts the oldest (/tmp/home/proj).
    expect(await C.switchFolder("/tmp/home/three")).toBe(true);
    await settle();
    expect(h.left).toEqual(["/tmp/home/proj"]);
    expect(C.joinedFolder("/tmp/home/proj")).toBe(false);
    expect(C.joinedFolder("/tmp/home/two")).toBe(true);
    expect(C.joinedFolder("/tmp/home/three")).toBe(true);
    expect(Object.keys(C.conn.folders)).toHaveLength(2);
  });

  it("keeps a busy warm folder joined until its work finishes", async () => {
    vi.useFakeTimers();
    const flush = async () => {
      for (let i = 0; i < 10; i += 1) await vi.advanceTimersByTimeAsync(0);
    };
    try {
      let busyProj = true;
      h.routes.set("GET /v1/engine", ({ dir }) =>
        dir === "/tmp/home/proj"
          ? { busy_chats: busyProj ? 1 : 0, running_helpers: 0, waiting_chats: 0 }
          : { busy_chats: 1, running_helpers: 0, waiting_chats: 0 },
      );
      await C.start();
      await flush();
      expect(await C.switchFolder("/tmp/home/two")).toBe(true);
      await flush();
      expect(await C.switchFolder("/tmp/home/three")).toBe(true);
      await flush();
      // Both older folders are busy, so neither is evicted yet.
      expect(h.left).toEqual([]);
      expect(C.joinedFolder("/tmp/home/proj")).toBe(true);
      expect(C.joinedFolder("/tmp/home/two")).toBe(true);
      expect(C.joinedFolder("/tmp/home/three")).toBe(true);

      // Once /tmp/home/proj becomes idle, the scheduled recheck leaves it.
      busyProj = false;
      await vi.advanceTimersByTimeAsync(30_000);
      await flush();
      expect(h.left).toEqual(["/tmp/home/proj"]);
      expect(C.joinedFolder("/tmp/home/proj")).toBe(false);
      expect(C.joinedFolder("/tmp/home/two")).toBe(true);
      expect(C.joinedFolder("/tmp/home/three")).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });

  it("keeps a folder tracked when engine_leave_folder fails", async () => {
    await C.start();
    await settle();
    expect(await C.switchFolder("/tmp/home/two")).toBe(true);
    await settle();
    h.leaveFail = { code: "transport", message: "ipc failed" };
    expect(await C.switchFolder("/tmp/home/three")).toBe(true);
    await settle();
    // Failed leave must not drop /tmp/home/proj from conn.folders.
    expect(h.left).toEqual([]);
    expect(C.joinedFolder("/tmp/home/proj")).toBe(true);
    expect(C.conn.folders["/tmp/home/proj"]).toBeDefined();
  });

  it("fails closed when the busy-status check fails and holds busy sidebar drops until idle", async () => {
    vi.useFakeTimers();
    const flush = async () => {
      for (let i = 0; i < 10; i += 1) await vi.advanceTimersByTimeAsync(0);
    };
    try {
      let mode = "error";
      h.routes.set("GET /v1/engine", ({ dir }) => {
        if (dir === "/tmp/home/proj") {
          if (mode === "error") return Promise.reject({ code: "transport", message: "slow" });
          if (mode === "busy") return { busy_chats: 1, running_helpers: 0, waiting_chats: 0 };
        }
        return { busy_chats: 0, running_helpers: 0, waiting_chats: 0 };
      });
      const list = await import("./listfolders.svelte.js");
      list.keepFolders(["/tmp/home/proj", "/tmp/home/two"]);
      await C.start();
      await flush();
      expect(await C.switchFolder("/tmp/home/two")).toBe(true);
      await flush();

      // Dropping a folder whose status check errors must fail closed (keep tracked).
      list.dropFolder("/tmp/home/proj");
      await flush();
      expect(h.left).toEqual([]);
      expect(C.joinedFolder("/tmp/home/proj")).toBe(true);

      // Still busy on recheck -> stays tracked.
      mode = "busy";
      await vi.advanceTimersByTimeAsync(30_000);
      await flush();
      expect(h.left).toEqual([]);
      expect(C.joinedFolder("/tmp/home/proj")).toBe(true);

      // Once idle, recheck leaves it cleanly.
      mode = "idle";
      await vi.advanceTimersByTimeAsync(30_000);
      await flush();
      expect(h.left).toEqual(["/tmp/home/proj"]);
      expect(C.joinedFolder("/tmp/home/proj")).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  it("a chat's calls go to its folder once that folder is joined", async () => {
    const api = await import("../engine/api.js");
    const seen = [];
    api.setChatFolder((sid) => (sid === "S2" ? { dir: "/tmp/home/two", joined: true } : null));
    expect(seen).toEqual([]);
    const { api: routes } = api;
    h.routes.set("GET sessions/S2", { id: "S2" });
    await routes.getSession("S2");
    const call = h.calls.filter((c) => c.path === "sessions/S2").at(-1);
    expect(call?.dir).toBe("/tmp/home/two");
  });

  it("a warm folder taken off the left list lets its engine link go", async () => {
    const list = await import("./listfolders.svelte.js");
    list.keepFolders(["/tmp/home/proj", "/tmp/home/two"]);
    await C.start();
    await settle();
    expect(await C.switchFolder("/tmp/home/two")).toBe(true);
    await settle();
    expect(C.joinedFolder("/tmp/home/proj")).toBe(true);
    list.dropFolder("/tmp/home/proj");
    list.dropFolder("/tmp/home/two");
    await settle();
    // The shown folder (/tmp/home/two) stays; the warm non-shown one leaves.
    expect(h.left).toEqual(["/tmp/home/proj"]);
    expect(C.joinedFolder("/tmp/home/proj")).toBe(false);
    expect(C.joinedFolder("/tmp/home/two")).toBe(true);
  });

  it("a folder that can't be shown says so, with Try again", async () => {
    await C.start();
    h.notices.length = 0;
    h.showFail = { code: "engine_unavailable", message: "Crush Desktop is reconnecting to the Crush engine; try again in a moment." };
    expect(await C.switchFolder("/tmp/home/other")).toBe(false);
    const notice = h.notices.find((n) => n.kind === "error");
    expect(notice?.text).toContain("other");
    expect(notice?.text).toContain("reconnecting");
  });

  it("another folder's sub-agent that ended leaves its row", async () => {
    const helpers = await import("./helperchats.svelte.js");
    helpers.startHelperChats();
    await C.start();
    helpers.helperChats.byId.c1 = { id: "c1", parent: "p1", name: "helper", dir: "/tmp/home/two", running: true };
    await deliver({ ...ev("helper", "updated", { child_session_id: "c1", session_id: "p1", status: "done" }), folder: "/tmp/home/two" });
    expect(helpers.helperChats.byId.c1).toBeUndefined();
  });
});
