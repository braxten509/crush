// Seamless model switching (owner, 2026-12-06): a switch in Settings >
// Fallback, off by default, kept in this window's local storage. When on,
// the chat hides what a fallback move leaves behind: the error on the reply
// it cut short, the "Switched to …" line and the "continue" Crush sent after.
// The engine marks those (part data "fallback"); timeline.js skips them.
// Lines saying a chat waits for a refill stay shown.
const KEY = "crush-desktop.seamless-switching";

function readFlag() {
  try {
    return globalThis.localStorage?.getItem(KEY) === "on";
  } catch {
    return false;
  }
}

export const seamless = $state({ on: readFlag() });

export function setSeamless(on) {
  seamless.on = Boolean(on);
  try {
    globalThis.localStorage?.setItem(KEY, on ? "on" : "off");
  } catch {
    // Not kept past this run; the switch still works.
  }
}
