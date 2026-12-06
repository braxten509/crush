// The all-folder catalog (GET saved-sessions), by chat id: the titles and
// times of open chats of other folders in the left list (openlist.js). Read
// when the window joins a folder and every 30 s while connected. With it,
// what those chats are doing, asked of their own folders' engines (states).
import { untrack } from "svelte";
import { api } from "../engine/api.js";
import { folderChatStates } from "../engine/commands.js";
import { onEvent, onFolderEvent, onFolderResync } from "../engine/events.js";
import { conn, inFolder } from "./connection.svelte.js";
import { openChats } from "./openchats.svelte.js";
import { readStart, sessions, setChatState } from "./sessions.svelte.js";

export const folders = $state({ byId: {}, states: {} });

const REFRESH_MS = 30_000;
let seq = 0;

export async function loadCatalog() {
  const mine = ++seq;
  const dirs = new Set(openChats.list.map((chat) => chat.dir).filter(Boolean));
  const current = conn.project.path || conn.project.cwd;
  if (current) dirs.add(current);
  const lists = await Promise.all([...dirs].map(async (dir) => {
    try {
      return await api.savedSessions("", 0, dir);
    } catch (error) {
      console.error("chat catalog read failed", dir, error?.message ?? error);
      return Object.values(folders.byId).filter((s) => s.Directory === dir);
    }
  }));
  if (mine === seq) folders.byId = Object.fromEntries(lists.flat().filter((s) => s?.ID).map((s) => [s.ID, s]));
}

// The shared open list may arrive after the connection event.
$effect.root(() => {
  $effect(() => {
    if (conn.state !== "connected" || !openChats.loaded) return;
    void openChats.list;
    void conn.project.path;
    untrack(loadCatalog);
  });
});

// The open chats of other folders, what each is doing (owner, 2026-10-21:
// check every 30 s): {id: {is_busy, has_unfinished_work, pending_prompt}}.
// A chat this window holds a record of takes the state into that record.
export async function loadStates() {
  const chats = openChats.list.filter((c) => c?.id && c.dir && !inFolder(c.dir)).map((c) => ({ id: c.id, dir: c.dir }));
  const client = conn.clientId;
  let found = {};
  const since = readStart();
  if (chats.length > 0) {
    try {
      found = (await folderChatStates(chats)) ?? {};
    } catch (error) {
      console.error("other folders' chat check failed", error?.message ?? error);
      return;
    }
  }
  if (conn.clientId !== client) return;
  const states = {};
  for (const c of chats) {
    const s = found[c.id];
    if (!s || inFolder(c.dir)) continue;
    states[c.id] = { is_busy: s.is_busy === true, has_unfinished_work: s.has_unfinished_work === true, pending_prompt: s.pending_prompt ?? "", title: s.title ?? "" };
    if (sessions.byId[c.id]) setChatState(c.id, states[c.id], since);
  }
  folders.states = states;
}

// Between the checks, a running folder's chat state comes as its work
// starts, ends or begins waiting (the helper's watch.rs reads the record
// then), so the left list's dots and titles follow at once (owner, 2026-10-22).
onFolderEvent("chat_state", (_kind, s) => {
  const listed = s?.id && openChats.list.find((c) => c.id === s.id);
  if (!listed || inFolder(listed.dir)) return;
  const state = { is_busy: s.is_busy === true, has_unfinished_work: s.has_unfinished_work === true, pending_prompt: s.pending_prompt ?? "", title: s.title ?? "" };
  folders.states = { ...folders.states, [s.id]: state };
  if (state.title && folders.byId[s.id] && folders.byId[s.id].Title !== state.title) {
    folders.byId = { ...folders.byId, [s.id]: { ...folders.byId[s.id], Title: state.title } };
  }
  if (sessions.byId[s.id]) setChatState(s.id, state);
});

onFolderResync(() => {
  if (conn.state !== "connected") return;
  loadStates();
});

let timer = null;

onEvent("connection", (_kind, ev) => {
  if (ev?.state !== "connected") return;
  loadStates();
  timer ??= setInterval(() => {
    if (conn.state !== "connected" || globalThis.document?.visibilityState === "hidden") return;
    loadCatalog();
    loadStates();
  }, REFRESH_MS);
});
