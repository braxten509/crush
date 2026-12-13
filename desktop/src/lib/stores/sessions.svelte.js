// The chat list and the shown chat (desktop-design 1.5.3; LIST-012, LIST-033 to
// LIST-037, TYPE-041, TYPE-049). The list holds the top-level chats, newest
// first, as the engine lists them (internal/db/sql/sessions.sql:36-40); agent
// tools' and title chats are only remembered as children of their chat.
import { api, onSend, setCurrentSession } from "../engine/api.js";
import { onEvent, onResync, withHeld } from "../engine/events.js";
import { chatOf, isFinished, load, markStoppedTurn, messages, parseAgentChatId, readyChat, returnDraft, unload } from "./messages.svelte.js";
import { keepPromptsFor, seedMarks } from "./prompts.svelte.js";
import { clearNotice, notify } from "./ui.svelte.js";
import { dropFiles, setFiles, startFilesRead, ws } from "./workspace.svelte.js";

export const sessions = $state({
  byId: {},
  order: [],
  currentId: "",
  // The temporary row while a requested new chat is being saved.
  draft: false,
  // The folder the draft row belongs to, while it shows.
  draftDir: "",
  loaded: false,
  live: {}, // sid → true while a chat this window has not loaded is replying (1.5.3)
  opening: null, // null | {id, title, startedAt}: the chat a switch is opening (LIST-034)
  sent: {}, // sid → {run_id: true}: this window's sends without their run_complete yet (busy (b))
  activity: {}, // sid → updated_at of its newest message when newer than the record's (the list place)
});

// The four fields only a read fills (engine design 5.1(a), engine-design.md:193).
const PROTECTED = { is_busy: false, attached_clients: 0, has_unfinished_work: false, pending_prompt: "" };

// A read and the events that arrive while it is on its way: a read started
// before a run_complete (busy), a prompt_pending (prompt) or a live-flag change
// (live) must not undo them with what it computed before. readStart() marks
// the read; stamp() marks the event.
let clock = 0;
const stamps = new Map();
export function readStart() {
  clock += 1;
  return clock;
}
function stamp(sid, field) {
  clock += 1;
  stamps.set(`${field}:${sid}`, clock);
}
function changedSince(sid, field, since) {
  return (stamps.get(`${field}:${sid}`) ?? 0) > since;
}

const childParent = new Map(); // a child chat's id → its parent's id (session events with a parent)
const lastSource = new Map(); // sid → "event" | "read": where the stored record's other fields came from
// Chats this window stopped: sid → the stopped turn's id (the engine's
// Stop answer; null until it comes). Late steps of that turn (messages with
// its turn_id) do not make the chat busy. The mark ends when that turn's
// run_complete comes, a message of another turn arrives, a new send starts,
// a read made after the Stop says idle, or the Stop fails or stopped nothing.
const stopping = new Map();
// sid → ids of turns whose run_complete came (the newest few), so a Stop
// answer that arrives after its turn already ended ends the mark at once.
const finishedTurns = new Map();
export function isStopping(sid) {
  return stopping.has(sid);
}
export function stoppedTurn(sid) {
  return stopping.get(sid) ?? null;
}
export function endStopping(sid) {
  stopping.delete(sid);
}
function noteFinishedTurn(sid, turn) {
  if (!sid || !turn) return;
  const seen = finishedTurns.get(sid) ?? [];
  finishedTurns.set(sid, [...seen.slice(-15), turn]);
}

function storeSession(s, { fromEvent, since }) {
  const stored = sessions.byId[s.id];
  let next;
  if (fromEvent) {
    next = { ...s };
    for (const [key, empty] of Object.entries(PROTECTED)) next[key] = stored ? stored[key] : empty;
    lastSource.set(s.id, "event");
  } else {
    // An event newer than this read (or as new: events win ties, as
    // applyLoadedSession keeps the newer record, session_load.go:274-277)
    // keeps its fields; the four computed ones are the read's.
    const storedAt = stored?.updated_at ?? 0;
    const readAt = s.updated_at ?? 0;
    const keep = Boolean(stored) && (storedAt > readAt || (storedAt === readAt && lastSource.get(s.id) === "event"));
    next = keep ? { ...stored } : { ...s };
    if (!keep) lastSource.set(s.id, "read");
    next.attached_clients = s.attached_clients ?? 0;
    next.has_unfinished_work = s.has_unfinished_work === true;
    // Only a read made after the Stop (and any later busy change) may end it.
    if (s.is_busy !== true && !changedSince(s.id, "busy", since)) stopping.delete(s.id);
    const isStopping = stopping.has(s.id);
    next.is_busy = isStopping ? false : (changedSince(s.id, "busy", since) ? (stored?.is_busy ?? false) : s.is_busy === true);
    if (changedSince(s.id, "prompt", since)) {
      next.pending_prompt = stored?.pending_prompt ?? "";
    } else {
      next.pending_prompt = s.pending_prompt ?? "";
      seedMarks(s.id, next.pending_prompt);
    }
    // The live flag of a chat not loaded becomes the read's is_busy (the
    // list's and each chat's reads alike, so a chat that ends with no event
    // stops working).
    if (messages.bySession[s.id]?.status !== "ready" && !changedSince(s.id, "live", since)) {
      if (!isStopping && s.is_busy === true) sessions.live[s.id] = true;
      else delete sessions.live[s.id];
    }
  }
  const wasHidden = lockHidden(s.id);
  if (stored?.lock_state !== next.lock_state) {
    stamp(s.id, "lock");
    if (next.lock_state === "locking") watchLock(s.id);
  }
  sessions.byId[s.id] = next;
  lockChanged(s.id, wasHidden);
}

// -- Locked chats (owner, 2026-11-03) --
// A locked chat's messages live only in the vault. While it is locked,
// being locked or unlocked, or waiting to go back after a crash, the
// window shows the locked page instead of its messages and keeps none of
// them in memory.

export const HIDDEN_LOCK = new Set(["locking", "locked", "unlocking", "relock"]);

// lockHidden: the chat shows the locked page.
export function lockHidden(sid) {
  return HIDDEN_LOCK.has(sessions.byId[sid]?.lock_state ?? "");
}

// Lock changes don't advance updated_at, so ordinary reads can lose to
// the initial locking event forever if the completion event is missed.
function watchLock(sid) {
  const since = readStart();
  const pending = () => sessions.byId[sid]?.lock_state === "locking" && !changedSince(sid, "lock", since);
  async function check() {
    if (!pending()) return;
    const record = await api.getSession(sid).catch(() => null);
    if (!pending()) return;
    if (record?.id === sid && record.lock_state === "locked") {
      upsertSession(record, { fromEvent: true });
      return;
    }
    setTimeout(check, 1000);
  }
  setTimeout(check, 1000);
}

const lockHooks = [];

// onLockChange(hook): hook(sid) runs when a chat becomes hidden (the
// composer drops its draft).
export function onLockChange(hook) {
  lockHooks.push(hook);
}

function lockChanged(sid, wasHidden) {
  const hidden = lockHidden(sid);
  if (hidden && !wasHidden) {
    kept.delete(sid);
    unload(sid);
    for (const hook of lockHooks) hook(sid);
  } else if (!hidden && wasHidden && sid === sessions.currentId) {
    // Unlocked: its messages are back; read them.
    queueMicrotask(() => openChat(sid));
  }
}

// A completion event can beat the request's reply. Keep that event, but
// still accept a completed reply if only the start event has arrived.
async function applyLockReply(sid, request) {
  const since = readStart();
  const reply = await request();
  const state = sessions.byId[sid]?.lock_state;
  const completes = (state === "locking" && reply?.lock_state === "locked") ||
    (state === "unlocking" && reply && (!reply.lock_state || reply.lock_state === "unlocked"));
  if (!completes && changedSince(sid, "lock", since)) return;
  upsertSession(reply, { fromEvent: true });
}

// Lock the chat (the lock box); an unlocked locked chat is locked again.
// The password opens a closed vault; a wrong one answers "wrong_password" (shown under the
// field, no toast).
export async function lockChat(sid, { password = "" } = {}) {
  try {
    await applyLockReply(sid, () => api.lockChat(sid, { password }));
    return true;
  } catch (error) {
    if (error?.code === "wrong_password") return "wrong_password";
    notify("error", errorText(error));
    return false;
  }
}

// Unlock the chat with the vault password typed on the locked page; stop
// turns it into a normal chat for good ("Stop locking this chat").
export async function unlockChat(sid, { stop = false, password = "" } = {}) {
  try {
    await applyLockReply(sid, () => api.unlockChat(sid, { stop, password }));
    return true;
  } catch (error) {
    if (error?.code === "wrong_password") return "wrong_password";
    notify("error", errorText(error));
    return false;
  }
}

// Whether the vault is open ({exists, open}); null when it can't be told.
export async function vaultState(sid) {
  try {
    return await api.vaultState(sid);
  } catch {
    return null;
  }
}

// fromEvent keeps is_busy, attached_clients, has_unfinished_work and
// pending_prompt: session events never carry them (1.5.3). A read (the
// default) brings them; since (readStart()) guards what arrived meanwhile.
export function upsertSession(s, { fromEvent = false, since = Infinity } = {}) {
  if (!s?.id) return;
  if (s.parent_session_id) {
    childParent.set(s.id, s.parent_session_id);
    // A sub-agent's chat opened as a chat of its own is kept like any
    // chat, but out of the list's order (helperchats.svelte.js).
    if (helperChatIds.has(s.id)) storeSession(s, { fromEvent, since });
    return;
  }
  storeSession(s, { fromEvent, since });
  place(s.id);
}

// The sub-agent chats this window shows as chats (owner, 2026-10-21).
const helperChatIds = new Set();
export function allowHelperChat(id, allowed) {
  if (allowed) helperChatIds.add(id);
  else helperChatIds.delete(id);
}
export function isHelperChat(id) {
  return helperChatIds.has(id);
}

// What a chat of another folder is doing, from that folder's engine (the
// left list's 30 s check, owner 2026-10-21): its record's busy, background
// and prompt fields, and its live flag.
export function setChatState(id, state, since = null) {
  const stored = sessions.byId[id];
  if (!stored || !state) return;
  // Only a read known to start after the Stop may end it; a chat_state
  // event carries a read the helper made at some earlier moment.
  if (since !== null && state.is_busy !== true && !changedSince(id, "busy", since)) stopping.delete(id);
  const busyNow = !stopping.has(id) && state.is_busy === true;
  const incomingTitle = typeof state.title === "string" ? state.title.trim() : "";
  const hasRealStored = Boolean(stored.title && stored.title !== "New Session");
  const title = !incomingTitle || (incomingTitle === "New Session" && hasRealStored) ? stored.title : incomingTitle;
  sessions.byId[id] = { ...stored, title, is_busy: busyNow, has_unfinished_work: state.has_unfinished_work === true, pending_prompt: state.pending_prompt ?? "" };
  if (busyNow) sessions.live[id] = true;
  else delete sessions.live[id];
}

export function removeSession(id) {
  stopping.delete(id);
  finishedTurns.delete(id);
  childParent.delete(id);
  if (!sessions.byId[id]) return;
  delete sessions.byId[id];
  sessions.order = sessions.order.filter((x) => x !== id);
  delete sessions.live[id];
  delete sessions.sent[id];
  delete sessions.activity[id];
}

// Newest first by the record's updated_at or its newest message's.
function placeKey(id) {
  return Math.max(sessions.byId[id]?.updated_at ?? 0, sessions.activity[id] ?? 0);
}
function place(id) {
  const key = placeKey(id);
  const rest = sessions.order.filter((x) => x !== id);
  let i = 0;
  while (i < rest.length && placeKey(rest[i]) > key) i += 1;
  if (sessions.order[i] === id && sessions.order.length === rest.length + 1) return;
  sessions.order = [...rest.slice(0, i), id, ...rest.slice(i)];
}

// The top-level chat a chat belongs to ("" when this window cannot place it):
// a helper's or title chat's parent from its session record, an agent tool's
// chat from the loaded message that started it.
export function rootOf(sid) {
  let id = sid;
  for (let hops = 0; id && hops < 16; hops += 1) {
    if (sessions.byId[id]) return id;
    const parsed = parseAgentChatId(id);
    const parent = childParent.get(id) || (parsed ? chatOf(parsed.messageId) : "");
    if (!parent) return "";
    id = parent;
  }
  return "";
}

// -- Busy (1.5.3) --

// True when (a) the last read said is_busy, (b) this window sent and has no
// run_complete for that run yet, (c) the chat is loaded and has an assistant
// message a live event showed without a finish part, or (d) the live flag.
export function busy(id) {
  if (!id) return false;
  if (sessions.byId[id]?.is_busy) return true;
  const sent = sessions.sent[id];
  if (sent && Object.keys(sent).length > 0) return true;
  const chat = messages.bySession[id];
  if (chat?.status === "ready" && chat.active.size > 0) return true;
  return sessions.live[id] === true;
}

function clearSent(sid, runId) {
  const sent = sessions.sent[sid];
  if (!sent) return;
  if (!runId) {
    delete sessions.sent[sid];
    return;
  }
  if (!(runId in sent)) return;
  const rest = { ...sent };
  delete rest[runId];
  if (Object.keys(rest).length > 0) sessions.sent[sid] = rest;
  else delete sessions.sent[sid];
}

// (b): every send of this window, until its run_complete; a send the engine
// did not take starts no run.
onSend((body, call) => {
  const sid = body?.session_id;
  const runId = body?.run_id;
  if (sid) stopping.delete(sid);
  if (!sid || !runId) return;
  sessions.sent[sid] = { ...(sessions.sent[sid] ?? {}), [runId]: true };
  Promise.resolve(call).catch(() => clearSent(sid, runId));
});

// A run_complete clears (a), (b) for its run, and (d); the queue can start
// the next turn, whose messages make the chat busy again.
onEvent("run_complete", (_kind, done) => {
  const sid = done?.session_id;
  noteFinishedTurn(sid, done?.turn_id);
  if (!sid || !sessions.byId[sid]) return;
  stamp(sid, "busy");
  stamp(sid, "live");
  if (sessions.byId[sid].is_busy) sessions.byId[sid].is_busy = false;
  clearSent(sid, done.run_id);
  delete sessions.live[sid];
});

// An interrupt with nothing to send next: the chat is idle at once (CHAT-026,
// TYPE-046; interruptAgent sets the busy state to `continuing`, send.go:284-287).
export function settleBusy(sid) {
  if (!sid) return;
  stopping.set(sid, null);
  stamp(sid, "busy");
  stamp(sid, "live");
  if (sessions.byId[sid]?.is_busy) sessions.byId[sid].is_busy = false;
  delete sessions.sent[sid];
  delete sessions.live[sid];
}

// After the Stop request settles. A failed one ends the mark and reads the
// chat again, so a turn that still runs shows as busy. One that stopped no
// turn ends the mark. Otherwise the mark names the stopped turn: its replies
// are marked stopped; if it already ended, or a reply of a newer turn is
// already here, the mark ends; else the chat is read again and a read made
// now that says idle ends the mark (one that says busy is the stopped turn
// unwinding, still hidden).
export async function checkStopped(sid, stopped, turn = "") {
  if (!sid || !stopping.has(sid)) return;
  if (!stopped) stopping.delete(sid);
  else if (!turn) {
    // Nothing was running (or a manual summary, which names no turn): the
    // chat stays idle as Stop left it; a read now could still see the
    // canceled work unwinding and nothing would clear that busy again.
    stopping.delete(sid);
    return;
  } else {
    stopping.set(sid, turn);
    const newer = markStoppedTurn(sid, turn);
    if (newer || (finishedTurns.get(sid) ?? []).includes(turn)) {
      // Its run_complete already settled the chat; a read now could still
      // see the ended turn's dispatch entry and show busy again.
      stopping.delete(sid);
      return;
    }
  }
  const since = readStart();
  let read;
  try {
    read = await api.agentSession(sid);
  } catch {
    return;
  }
  if (read?.id === sid) upsertSession(read, { since });
}

// A message of a known chat: a newer one moves the chat up the list; in a
// chat this window has not loaded, an assistant message without finish sets
// the live flag and one with finish clears it (1.5.3).
export function noteChatMessage(sid, kind, m, { loaded = false } = {}) {
  // A message of another turn than the stopped one: that turn is new, and
  // its replies are not the stopped ones.
  const stopped = stoppedTurn(sid);
  if (stopped && m?.turn_id && m.turn_id !== stopped) stopping.delete(sid);
  const record = sessions.byId[sid];
  if (!record || kind === "deleted") return;
  const at = m.updated_at ?? 0;
  if (at > Math.max(record.updated_at ?? 0, sessions.activity[sid] ?? 0)) {
    sessions.activity[sid] = at;
    place(sid);
  }
  if (loaded || m.role !== "assistant" || stopping.has(sid)) return;
  stamp(sid, "live");
  if (!isFinished(m)) sessions.live[sid] = true;
  else delete sessions.live[sid];
}

// The prompt_pending mark of a root chat (the prompts store keeps both kinds).
export function markPromptPending(root, value) {
  const record = sessions.byId[root];
  if (!record) return;
  stamp(root, "prompt");
  if (record.pending_prompt !== value) record.pending_prompt = value;
}

// -- Session events --

const readOnce = new Set();

async function readChat(id) {
  const since = readStart();
  try {
    const s = await api.getSession(id);
    if (s?.id === id && sessions.byId[id]) upsertSession(s, { since });
  } catch (error) {
    console.error("chat read failed", error);
  }
}

// A record from an event; a chat this window has not seen is read once, which
// brings what the events never carry (1.5.3). An `updated` for an unseen chat
// is read the same way (its `created` came before this window listened).
onEvent("session", (kind, s) => {
  if (!s?.id) return;
  if (kind === "deleted") {
    chatDeleted(s.id);
    return;
  }
  if (s.parent_session_id && !helperChatIds.has(s.id)) {
    childParent.set(s.id, s.parent_session_id);
    return;
  }
  const seen = Boolean(sessions.byId[s.id]);
  upsertSession(s, { fromEvent: true });
  if (!seen && !readOnce.has(s.id)) {
    readOnce.add(s.id);
    readChat(s.id);
  }
});

const ownDeletes = new Set();

// Phase 5's delete goes through here, so this window's own delete shows no
// "deleted elsewhere" notice.
export async function deleteChat(id) {
  ownDeletes.add(id);
  try {
    return await api.deleteSession(id);
  } catch (error) {
    ownDeletes.delete(id);
    throw error;
  }
}

// LIST-034: a chat deleted while it opens is abandoned. LIST-037: the shown
// chat deleted elsewhere leaves the window on the landing state with a notice
// (the terminal starts a new chat, internal/ui/model/update_workspace.go:119-126).
function chatDeleted(id) {
  if (!sessions.byId[id]) {
    childParent.delete(id);
    return;
  }
  if (sessions.opening?.id === id) abandonOpen();
  const shown = sessions.currentId === id;
  const own = ownDeletes.delete(id);
  removeSession(id);
  if (shown) {
    showLanding();
    if (!own) notify("info", "This chat was deleted elsewhere.");
  }
  forget(id);
}

// -- The list --

function applyList(list, since) {
  const listed = [];
  for (const s of list) {
    if (!s?.id || s.parent_session_id || listed.includes(s.id)) continue;
    listed.push(s.id);
    storeSession(s, { fromEvent: false, since });
  }
  const inList = new Set(listed);
  for (const id of Object.keys(sessions.byId)) {
    if (!inList.has(id) && !openIds.has(id) && !helperChatIds.has(id) && id !== sessions.currentId && id !== sessions.opening?.id) removeSession(id);
  }
  const extra = sessions.order.filter((id) => !inList.has(id) && sessions.byId[id]);
  sessions.order = listed;
  for (const id of extra) place(id);
}

// GET sessions, with session events held so none lands before the list.
export async function loadSessions({ since = readStart() } = {}) {
  await withHeld(["session"], async () => {
    const list = await api.listSessions();
    applyList(Array.isArray(list) ? list : [], since);
  });
  sessions.loaded = true;
}

// After a reconnect: sends from before it have their run_complete or not, and
// the list's is_busy says which chats still run; a chat that was opening is
// opened again (SIDE-030; internal/ui/model/agent_events.go:52-62).
onResync(async () => {
  const since = readStart();
  sessions.sent = {};
  await loadSessions({ since });
  if (sessions.opening) openChat(sessions.opening.id);
});

// -- Showing a chat --

// Each report waits for the one before it: the engine keeps the last one to
// arrive, and a landing page's "" landing after the new chat's would hold
// back that chat's permission requests (START-012).
let reporting = Promise.resolve();
function report(sid) {
  reporting = reporting.then(() => setCurrentSession(sid)).catch((error) => console.error("current session report failed", error));
}

function errorText(error) {
  return error?.message ?? String(error);
}

let openSeq = 0;
export function chatSelectionVersion() {
  return openSeq;
}
let folderHandoff = null;

// Typing can start as soon as the chat is visible. Sending needs its engine.
export function holdSendsForFolder(id, ready) {
  const handoff = { id, ready };
  folderHandoff = handoff;
  const clear = () => {
    if (folderHandoff === handoff) folderHandoff = null;
  };
  ready.then(clear, clear);
}

let deferred = []; // sends made while a switch was pending (TYPE-049)

// A send while another chat opens is meant for that chat: it waits for the
// open and goes to it, or returns to the field when the open fails
// (deferSendDuringSwitch, internal/ui/model/session_load.go:155-193). send is
// {run(sid), text, attachments, hidden, shell}. True when it was held.
export function deferSend(send) {
  if (!sessions.opening && folderHandoff?.id === sessions.currentId) {
    const { id, ready } = folderHandoff;
    ready.then((joined) => {
      if (joined && sessions.currentId === id && !sessions.opening) return send.run(id);
      restoreOne(send, id);
    }, () => restoreOne(send, id)).catch((error) => console.error("a held send failed", error));
    return true;
  }
  if (!sessions.opening || sessions.opening.id === sessions.currentId) return false;
  deferred.push({ ...send, targetId: sessions.opening.id });
  return true;
}

function restoreOne(send, targetId = sessions.currentId) {
  if (send.shell) notify("warn", "Shell command not run: the conversation did not open");
  else if (!send.hidden) returnDraft(targetId, { text: send.text ?? "", attachments: send.attachments ?? [] });
}

function runDeferred(sid) {
  const sends = deferred;
  deferred = [];
  for (const send of sends) {
    if (send.targetId && send.targetId !== sid) {
      restoreOne(send, sid);
      continue;
    }
    Promise.resolve()
      .then(() => (sessions.currentId === sid && (!sessions.opening || sessions.opening.id === sid) ? send.run(sid) : restoreOne(send)))
      .catch((error) => console.error("a held send failed", error));
  }
}

// restoreDeferredSends (session_load.go:176-193): a shell command is not run;
// a prompt goes back to the field of the chat still shown.
function restoreDeferred() {
  const sends = deferred;
  deferred = [];
  for (const send of sends) restoreOne(send);
}

// Switching to a different chat while another is opening drops that open and
// returns its held prompts instead of sending them to the new chat.
function abandonOtherOpening(nextId) {
  if (!sessions.opening || sessions.opening.id === nextId) return;
  const other = sessions.opening.id;
  sessions.opening = null;
  restoreDeferred();
  if (other !== sessions.currentId) unload(other);
}

// Drops the switch in flight, so its late result is ignored, and gives its
// held sends back (abandonSessionLoad, session_load.go:144-153).
function abandonOpen() {
  if (!sessions.opening) return;
  const id = sessions.opening.id;
  sessions.opening = null;
  openSeq += 1;
  restoreDeferred();
  if (id !== sessions.currentId) unload(id);
  report(sessions.currentId);
}

// Leaving a chat: a reply it was writing stays visible in the list through
// the live flag. Its messages and files stay loaded (events keep them
// current while its folder's engine is joined; a chat of another folder is
// read again when it shows), so switching back shows it at once, from any
// folder (owner, 2026-10-20: "keep a chat loaded when I switch"); only the
// last KEEP chats left stay.
const KEEP = 6;
const kept = new Map(); // chat id → its record, chats left kept loaded, oldest first

// Called with each chat the window leaves, after the next one is set.
const leaveHooks = [];
export function onLeave(hook) {
  leaveHooks.push(hook);
}

function leave(sid) {
  for (const hook of leaveHooks) hook(sid);
  const chat = messages.bySession[sid];
  if (chat?.status === "ready" && chat.active.size > 0 && sessions.byId[sid]) {
    stamp(sid, "live");
    sessions.live[sid] = true;
  }
  if (chat?.status !== "ready" || !sessions.byId[sid]) {
    forget(sid);
    return;
  }
  keep(sid, sessions.byId[sid]);
}

// Open chats (the list shared with the terminal) stay kept past KEEP, so
// every one shows at once (owner, 2026-10-21).
const openIds = new Set();
export function setOpenChats(ids) {
  openIds.clear();
  for (const id of ids) openIds.add(id);
}

function keep(sid, record) {
  kept.delete(sid);
  kept.set(sid, record);
  while (kept.size > KEEP) {
    const oldest = [...kept.keys()].find((id) => !openIds.has(id));
    if (oldest === undefined) break;
    forget(oldest);
  }
}

// Loads a chat this window does not show yet and keeps it, so a click on it
// shows it at once (open chats at startup, owner 2026-10-21). Resolves true
// when it is kept.
const preloads = new Map();
export function preloadChat(id) {
  if (!preloads.has(id)) {
    const read = readPreloadedChat(id).finally(() => preloads.delete(id));
    preloads.set(id, read);
  }
  return preloads.get(id);
}

async function readPreloadedChat(id) {
  if (!id || id === sessions.currentId || sessions.opening?.id === id || messages.bySession[id]) return false;
  if (lockHidden(id)) return false; // a locked chat's messages stay in the vault
  // Both read routes check the lock in the owning database. Start both while
  // the directory is known, then check the returned record before showing it.
  const [record, loaded] = await Promise.allSettled([api.getSession(id), load(id)]);
  if (id === sessions.currentId || sessions.opening?.id === id) return false;
  if (record.status === "fulfilled" && HIDDEN_LOCK.has(record.value?.lock_state)) {
    upsertSession(record.value);
    unload(id);
    return false;
  }
  if (record.status === "rejected" || !record.value?.id || loaded.status === "rejected" ||
      !loaded.value || lockHidden(id) || messages.bySession[id]?.status !== "ready") {
    unload(id);
    return false;
  }
  keep(id, record.value);
  return true;
}

function forget(sid) {
  kept.delete(sid);
  unload(sid);
  dropFiles(sid);
}

// A kept chat, ready to show at once (from any folder).
export function isKept(sid) {
  return kept.has(sid) && messages.bySession[sid]?.status === "ready";
}

// Exported for closing the last listed chat (closed.svelte.js, P4.1), which
// leaves a busy chat too.
export function showLanding() {
  openSeq += 1;
  abandonOpen();
  const old = sessions.currentId;
  sessions.currentId = "";
  keepPromptsFor("");
  report("");
  if (old) leave(old);
}

// LIST-034, LIST-035, TYPE-049 (loadSession and applyLoadedSession,
// internal/ui/model/session.go:86-133, session_load.go:265-353): the chat's
// record, file history and messages are read at once; a newer switch wins; a
// failure keeps the window where it was. Resolves true when the chat shows.
// File events wait until the chat's file history is set, as in the resync
// (1.5.4): a history the engine read before an event never overwrites it, and
// an event for a chat with no list yet is not dropped.
export async function openChat(id) {
  if (!id) return false;
  let filesSet;
  withHeld(["file"], () => new Promise((resolve) => (filesSet = resolve)));
  try {
    return await showChat(id);
  } finally {
    filesSet();
  }
}

// A failed file history read: the chat opens with an empty FILES list, and the
// warning stays with a way to try again (owner, 2026-10-20).
const HISTORY_FAILED = "Couldn't read this chat's file history, so its changed files are not listed";
function noteHistoryFailed(id) {
  notify("warn", HISTORY_FAILED, 0, { label: "Try again", run: () => retryHistory(id) });
}
async function retryHistory(id) {
  const read = startFilesRead(id);
  try {
    const list = await api.history(id);
    if (setFiles(id, list, read)) clearNotice(HISTORY_FAILED);
  } catch (error) {
    console.error("file history read failed", errorText(error));
    noteHistoryFailed(id);
  }
}

// The join or folder switch still under way, if any (connection.svelte.js
// hands it over): a chat picked meanwhile is read once the window has its
// engine. Read at once, it went to no engine and failed with "has not joined
// a Crush engine" even though the switch then showed the chat (owner,
// 2026-10-21: a second click on a chat whose folder was still joining).
let joinWait = () => null;
export function setJoinWait(wait) {
  joinWait = wait;
}

async function showChat(id) {
  if (id !== sessions.currentId && isKept(id)) return showKept(id);
  openSeq += 1;
  const seq = openSeq;
  const pending = joinWait();
  if (pending) await pending.catch(() => {});
  if (seq !== openSeq) return false;
  abandonOtherOpening(id);
  if (id !== sessions.currentId) {
    if (sessions.opening?.id !== id) sessions.opening = { id, title: sessions.byId[id]?.title ?? "", startedAt: Date.now() };
  } else if (sessions.opening) {
    const other = sessions.opening.id;
    sessions.opening = null;
    restoreDeferred();
    if (other !== id) unload(other);
  }
  report(id);
  const since = readStart();
  // A locked chat shows its locked page: its record only, no messages.
  if (lockHidden(id)) return showLocked(id, seq, since);
  // The file history only fills FILES (SIDE-008): unlike the terminal's load,
  // which fails as a whole (session.go:115-117), a failed history read opens
  // the chat with no files and a warning.
  let historyFailed = false;
  const filesRead = startFilesRead(id);
  const history = api.history(id).catch((error) => {
    console.error("file history read failed", errorText(error));
    historyFailed = true;
    return [];
  });
  const [read, files, loaded] = await Promise.allSettled([api.getSession(id), history, load(id)]);
  if (seq !== openSeq) {
    if (id !== sessions.currentId && sessions.opening?.id !== id) unload(id);
    return false;
  }
  const failed = [read, loaded].find((r) => r.status === "rejected");
  // Locked meanwhile, or a chat this window did not know was locked.
  if (read.status === "fulfilled" && HIDDEN_LOCK.has(read.value?.lock_state ?? "")) {
    unload(id);
    upsertSession(read.value, { since });
    return showLocked(id, seq, since);
  }
  if (failed || !read.value?.id) {
    if (sessions.opening?.id === id) sessions.opening = null;
    report(sessions.currentId);
    keepPromptsFor(sessions.currentId);
    restoreDeferred();
    if (id !== sessions.currentId) unload(id);
    const error = failed ? failed.reason : new Error(`session not found: ${id}`);
    notify("error", `Couldn't load this chat: ${errorText(error)}`, 5000, { label: "Try again", run: () => openChat(id) });
    return false;
  }
  if (loaded.value !== true) {
    if (sessions.opening?.id === id) sessions.opening = null;
    report(sessions.currentId);
    keepPromptsFor(sessions.currentId);
    restoreDeferred();
    return false; // the chat went away while it loaded
  }
  upsertSession(read.value, { since });
  setFiles(id, files.value, filesRead);
  if (historyFailed) noteHistoryFailed(id);
  const old = sessions.currentId;
  sessions.currentId = id;
  sessions.draft = false;
  if (sessions.opening?.id === id) sessions.opening = null;
  stamp(id, "live");
  delete sessions.live[id]; // its messages answer for it now (1.5.3)
  keepPromptsFor(id);
  if (old && old !== id) leave(old);
  runDeferred(id);
  return true;
}

// showLocked shows a locked chat: its record is read, its messages are not
// (they are in the vault); the conversation draws the locked page.
async function showLocked(id, seq, since) {
  let record;
  try {
    record = await api.getSession(id);
  } catch (error) {
    if (seq !== openSeq) return false;
    if (sessions.opening?.id === id) sessions.opening = null;
    report(sessions.currentId);
    keepPromptsFor(sessions.currentId);
    restoreDeferred();
    notify("error", `Couldn't load this chat: ${errorText(error)}`, 5000, { label: "Try again", run: () => openChat(id) });
    return false;
  }
  if (seq !== openSeq) return false;
  upsertSession(record, { since });
  const old = sessions.currentId;
  sessions.currentId = id;
  sessions.draft = false;
  if (sessions.opening?.id === id) sessions.opening = null;
  keepPromptsFor(id);
  if (old && old !== id) leave(old);
  restoreDeferred();
  return true;
}

// A kept chat shows at once; its record, files and messages are read again
// behind it (a reload keeps the shown messages while it reads). A chat of
// another folder shows before its folder is joined (refresh false); the
// caller reads it again once joined (shownJoined).
export function showKept(id, { refresh = true } = {}) {
  openSeq += 1; // a slower switch still on its way loses
  abandonOtherOpening(id);
  if (sessions.opening) sessions.opening = null;
  const record = kept.get(id);
  kept.delete(id);
  if (!sessions.byId[id] && record) upsertSession(record);
  const old = sessions.currentId;
  sessions.currentId = id;
  sessions.draft = false;
  stamp(id, "live");
  delete sessions.live[id];
  keepPromptsFor(id);
  if (old && old !== id) leave(old);
  if (!refresh) {
    // The engine still joined is the old folder's: it hears of this chat,
    // and sends held for another opening go back, once the folder is joined.
    restoreDeferred();
    return true;
  }
  report(id);
  runDeferred(id);
  refreshKept(id);
  return true;
}

// The shown chat's folder is joined: the engine learns it is shown, and it is
// read again.
export function shownJoined(id) {
  if (!id || sessions.currentId !== id) return;
  report(id);
  refreshKept(id);
}

async function refreshKept(id) {
  const since = readStart();
  const filesRead = startFilesRead(id);
  const [read, files] = await Promise.allSettled([api.getSession(id), api.history(id), load(id)]);
  if (read.status === "fulfilled" && read.value?.id && sessions.byId[id]) upsertSession(read.value, { since });
  if (files.status === "fulfilled" && (sessions.currentId === id || ws.files[id])) setFiles(id, files.value, filesRead);
}

// Save an empty chat when requested, so leaving it does not remove its row.
// A working chat keeps working in the list while the new one starts.
// dir is the folder the chat will belong to when the caller knows it (the
// left list's "+" on a folder): the draft row sits there, not under this
// window's folder (owner, 2026-10-23: the row showed under another folder).
export async function newChat(dir = "") {
  sessions.draftDir = dir;
  sessions.draft = true;
  try {
    await createChat();
    return true;
  } catch (error) {
    sessions.draft = false;
    sessions.draftDir = "";
    notify("error", `Couldn't start a chat: ${errorText(error)}`);
    return false;
  }
}

let creating = null;

// The shown chat's id; on the landing page it makes "New Session" first
// (ensureSession, internal/ui/model/send.go:33-55). A second call while the
// first is on its way gets the same chat.
export async function ensureSession() {
  if (sessions.currentId) return sessions.currentId;
  return createChat();
}

function createChat() {
  creating ??= (async () => {
    try {
      const created = await api.createSession({ title: "New Session" });
      if (!created?.id) throw new Error("the engine made no chat");
      upsertSession(created);
      readyChat(created.id);
      setFiles(created.id, []);
      // Leave only after saving succeeds. A failed request keeps the old
      // chat visible, and any pending open must not replace the new chat.
      showLanding();
      sessions.currentId = created.id;
      sessions.draft = false;
      sessions.draftDir = "";
      keepPromptsFor(created.id);
      report(created.id);
      return created.id;
    } finally {
      creating = null;
    }
  })();
  return creating;
}

// START-006: after joining, `-s ID` opens that chat and `-C` the newest one
// (loadInitialSession, internal/ui/model/session.go:330-351). An ID that is
// not a whole chat id (a hash or a prefix) and the error texts are START-021's
// (lib/sessionid.js, P3.9). Nothing happens once the user opened a chat.
export async function openLaunchChat({ session = "", continueLast = false } = {}) {
  if (sessions.currentId || sessions.opening) return false;
  if (session) return sessions.byId[session] ? openChat(session) : false;
  if (continueLast && sessions.order.length > 0) return openChat(sessions.order[0]);
  return false;
}

