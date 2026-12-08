// The open chats shared with the terminal's session list (internal/openchats,
// the helper's openchats.rs; owner, 2026-10-20: "the two should be in sync").
// The left list draws them (lib/leftlist/openlist.js). A chat this window
// shows is listed (and its title kept current); the list's × takes a chat
// off for every app; a chat taken off elsewhere while this window shows it
// makes way, as the × does. The list is read every 1.5 s, and after each
// change made here. A deleted chat leaves the list.
import { untrack } from "svelte";
import { openChatsAdd, openChatsGet, openChatsRemove } from "../engine/commands.js";
import { api, setChatFolder } from "../engine/api.js";
import { onEvent, onFolderResync } from "../engine/events.js";
import { chatClosed } from "../remote/share.js";
import { conn, inFolder, joinedFolder, switchFolder } from "./connection.svelte.js";
import { keepFolders } from "./listfolders.svelte.js";
import { load, messages, rootChatOf } from "./messages.svelte.js";
import { notify } from "./ui.svelte.js";
import { chatSelectionVersion, holdSendsForFolder, isHelperChat, isKept, openChat, preloadChat, sessions, setOpenChats, showKept, showLanding, shownJoined } from "./sessions.svelte.js";

export const openChats = $state({ list: [], loaded: false });

const POLL_MS = 1500;
let seq = 0;
let seenShown = ""; // the shown chat, once a read has listed it
const removing = new Set(); // local removals the shared list has yet to save

const sameChats = (a, b) =>
  a.length === b.length &&
  a.every((c, i) => c?.id === b[i]?.id && c?.dir === b[i]?.dir && c?.title === b[i]?.title && c?.opened === b[i]?.opened);

// Exported as refreshOpenChats for tests.
async function read() {
  const mine = ++seq;
  let list;
  try {
    list = await openChatsGet();
  } catch (error) {
    console.error("open chats read failed", error?.message ?? error);
    return;
  }
  if (mine !== seq) return;
  const before = openChats.list;
  const next = Array.isArray(list) ? list.filter((c) => !removing.has(c.id)) : [];
  if (!sameChats(before, next)) openChats.list = next;
  // A chat closed in the terminal stops its phone share (owner, 2026-10-21).
  for (const c of before) if (!openChats.list.some((n) => n.id === c.id)) chatClosed(c.id);
  openChats.loaded = true;
  // Their folders stay in the left list after their last chat closes.
  keepFolders(openChats.list.map((c) => c.dir));
  setOpenChats(openChats.list.map((c) => c.id));
  preloadOpen();
  const shown = sessions.currentId;
  const listed = openChats.list.some((c) => c.id === shown);
  if (shown && listed) seenShown = shown;
  // Closed in the terminal while shown here: it makes way.
  if (shown && !listed && seenShown === shown) {
    seenShown = "";
    leaveShown(shown);
  }
}

// Every open chat is loaded and kept behind the shown one, one at a time,
// this folder's first, so each shows at once when picked (owner,
// 2026-10-21) and stays drawn (TimelineStack; owner, 2026-10-22: "all chats
// should stay open"). Chats of other folders are read from their saved
// files (api.js setOtherFolder). Each is tried once per joined folder.
let folderPick = null;
const tried = new Set();
let preloading = false;
async function preloadOpen() {
  if (preloading || conn.state !== "connected") return;
  preloading = true;
  try {
    while (!folderPick) {
      const dir = folderNow();
      const untried = (c) => !tried.has(`${dir}\n${c.id}`) && c.id !== sessions.currentId;
      const next = openChats.list.find((c) => c.dir === dir && untried(c)) ?? openChats.list.find(untried);
      if (!next || conn.state !== "connected") break;
      tried.add(`${dir}\n${next.id}`);
      await preloadChat(next.id);
    }
  } finally {
    preloading = false;
  }
}

const sameDir = (a, b) => {
  const clean = (path) => String(path ?? "").replace(/\/+$/u, "");
  return clean(a) !== "" && clean(a) === clean(b);
};

// The folder of a listed chat (or of an agent's chat inside one), and whether
// this window keeps that folder joined: a joined folder answers through its own
// engine, and only a folder the window has not joined is read from its saved
// files (owner, 2026-10-22: several folders are open at once).
function chatFolderOf(sid) {
  return untrack(() => {
    const root = rootChatOf(sid);
    if (!root || root === sessions.opening?.id) return null;
    const dir = folderPick?.id === root ? folderPick.dir : openChats.list.find((c) => c.id === root)?.dir;
    if (!dir) return null;
    return { dir, joined: inFolder(dir) || joinedFolder(dir) };
  });
}
setChatFolder(chatFolderOf);

// The drawn chats of another folder are read again: that folder's events may
// have been missed (its stream just started, or this window just left it).
const pendingResyncs = new Set();
function rereadFolder(dir) {
  if (folderPick) {
    pendingResyncs.add(dir);
    return;
  }
  for (const c of openChats.list) {
    if (c.id === sessions.currentId || (dir && !sameDir(c.dir, dir)) || inFolder(c.dir)) continue;
    if (messages.bySession[c.id]?.status === "ready") load(c.id).catch((error) => console.error("rereading a chat failed", error?.message ?? error));
  }
}
onFolderResync(rereadFolder);

function folderNow() {
  return conn.project.path || conn.project.cwd || "";
}

let dropped = ""; // the shown chat just closed here: not listed again while it still shows
let lastWrite = ""; // the last add sent, so a write the file did not take is not sent again and again

// Lists the chat this window shows, or writes its new title.
async function listShown(id, title) {
  // A listed chat keeps its own folder: a chat of another folder shows
  // before the window has joined it (openInFolder), and was briefly listed
  // under the folder being left (owner, 2026-10-21).
  const known = openChats.list.find((c) => c.id === id);
  const dir = known?.dir || folderNow();
  // A sub-agent's chat is this window's only (helperchats.svelte.js).
  if (!id || !dir || id === dropped || isHelperChat(id)) return;
  if (known && known.dir === dir && (known.title === title || !title)) return;
  const write = JSON.stringify([id, dir, title]);
  if (known && write === lastWrite) return;
  lastWrite = write;
  try {
    await openChatsAdd(id, dir, title || "");
  } catch (error) {
    console.error("listing an open chat failed", error?.message ?? error);
  }
  read();
}

// Lists a chat of this folder again (a link to a closed branch, the search).
export async function listChat(id) {
  if (!id || !folderNow()) return false;
  await listShown(id, sessions.byId[id]?.title ?? "");
  return true;
}

// The shown chat makes way for the next listed chat of this folder, else the
// landing page.
function leaveShown(id) {
  const next = openChats.list.find((c) => c.id !== id && c.dir === folderNow() && sessions.byId[c.id]);
  if (!next || !isKept(next.id)) showLanding();
  if (next) openChat(next.id);
}

// The list's ×: off the list for every app, with its phone share; the shown
// chat makes way. Everything the chat still runs stops with it (owner,
// 2026-11-13); askCloseChat asks first when that is something. With
// mustStop (the chat runs something), a stop the engine refused keeps the
// chat listed, with the error shown.
export async function closeListed(id, { mustStop = false } = {}) {
  if (!id) return false;
  const dir = chatFolderOf(id)?.dir || folderNow();
  const stopped = api.stopChat(id).then(() => true).catch((error) => {
    const text = error?.message ?? String(error);
    console.error("stopping a closed chat's work failed", text);
    if (mustStop) {
      notify("error", `Could not stop the chat: ${text}`);
    }
    return false;
  });
  if (mustStop && !(await stopped)) return false;
  // Keep cleanup on the original chat's engine even after switching folders.
  stopped.then(() => api.closeSessionBranch(id, dir)).catch(() => {});
  stopped.then(() => api.indexChat(id, dir)).catch(() => {});
  const wasShown = sessions.currentId === id;
  removing.add(id);
  openChats.list = openChats.list.filter((c) => c.id !== id);
  chatClosed(id);
  if (wasShown) {
    seenShown = "";
    dropped = id;
    leaveShown(id);
  }
  try {
    await openChatsRemove(id);
  } catch (error) {
    console.error("closing an open chat failed", error?.message ?? error);
  } finally {
    removing.delete(id);
  }
  read();
  return true;
}

// Read the picked conversation while the window changes folders. A preloaded
// chat can be shown immediately, including one already being read for the list.
export async function openInFolder(dir, id) {
  const pick = { dir, id };
  folderPick = pick;
  try {
    if (inFolder(dir) && !conn.switching) return await openChat(id);

    const listed = openChats.list.some((chat) => chat.id === id);
    const shown = () => sessions.currentId === id;
    const switching = switchFolder(dir, { keepShown: true, chatId: id });
    if (!shown() && !isKept(id)) showLanding();
    let version = chatSelectionVersion();
    const stillPicked = () => folderPick === pick && conn.pickedChat === id && version === chatSelectionVersion()
      && (!listed || openChats.list.some((chat) => chat.id === id));

    const preload = !shown() && !isKept(id) ? preloadChat(id) : null;
    holdSendsForFolder(id, switching);
    const showReady = async () => {
      if (preload) await preload;
      if (stillPicked() && !shown() && isKept(id)) {
        showKept(id, { refresh: false });
        version = chatSelectionVersion();
      }
    };
    const [folder, preview] = await Promise.allSettled([switching, showReady()]);
    if (!stillPicked()) return false;
    if (folder.status === "rejected" || !folder.value || !inFolder(dir)) {
      if (shown()) showLanding();
      if (folder.status === "rejected") throw folder.reason;
      return false;
    }
    if (preview.status === "rejected") console.error("could not preload the picked chat", preview.reason);
    if (!shown()) return await openChat(id);
    shownJoined(id);
    return true;
  } finally {
    if (folderPick === pick) {
      folderPick = null;
      for (const dir of pendingResyncs.has("") ? [""] : pendingResyncs) rereadFolder(dir);
      pendingResyncs.clear();
      preloadOpen();
    }
  }
}

$effect.root(() => {
  // Whatever this window shows is open.
  $effect(() => {
    const id = sessions.currentId;
    const title = id ? (sessions.byId[id]?.title ?? "") : "";
    // An unlisted chat waits for the folder switch to end.
    const connected = conn.state === "connected" && conn.switching === 0;
    if (id !== dropped) dropped = "";
    if (id && connected) untrack(() => listShown(id, title));
  });
});

// A deleted chat is off the list for every app (the sessions store moves a
// shown one away itself).
onEvent("session", (kind, s) => {
  if (kind === "deleted") chatClosed(s?.id);
  if (kind !== "deleted" || !openChats.list.some((c) => c.id === s?.id)) return;
  if (seenShown === s.id) seenShown = "";
  openChats.list = openChats.list.filter((c) => c.id !== s.id);
  openChatsRemove(s.id)
    .catch((error) => console.error("closing a deleted chat failed", error?.message ?? error))
    .then(read);
});

let timer = null;

onEvent("connection", (_kind, ev) => {
  if (ev?.state !== "connected") return;
  read();
  // The folder just left is another folder now: its drawn chats catch up.
  rereadFolder("");
  timer ??= setInterval(() => {
    if (globalThis.document?.visibilityState !== "hidden") read();
  }, POLL_MS);
});

export { read as refreshOpenChats };
