<script>
  // Per-account usage stop rule popup (Option C): sets optional 5h, Weekly,
  // and Monthly minimum remaining percentages (1-100; blank = off) and
  // whether any single hit or all configured limits must hit to block.
  import { untrack } from "svelte";
  import Buttons from "../kit/Buttons.svelte";
  import Sheet from "../kit/Sheet.svelte";
  import { closeDialog } from "../../lib/dialogs.js";
  import { accountStopRule, saveAccountStopRule } from "../../lib/fallback/store.svelte.js";

  const ID = "account_stop_rule";

  let { kind = "", id = "", name = "" } = $props();

  const existing = untrack(() => accountStopRule(kind, id));
  let fiveHour = $state(existing?.five_hour ? String(existing.five_hour) : "");
  let weekly = $state(existing?.weekly ? String(existing.weekly) : "");
  let monthly = $state(existing?.monthly ? String(existing.monthly) : "");
  let mode = $state(existing?.mode === "all" ? "all" : "any");
  let error = $state("");
  let busy = $state(false);

  const help = [
    { key: "enter", text: "save" },
    { key: "esc", text: "cancel" },
  ];

  function parsePercent(raw, label) {
    const trimmed = String(raw ?? "").trim();
    if (trimmed === "") return { value: 0 };
    const n = Number(trimmed);
    if (!Number.isFinite(n) || n < 0 || n > 100) {
      return { error: `${label} must be between 0 and 100.` };
    }
    return { value: Math.round(n) };
  }

  async function save(clear = false) {
    if (busy) return;
    error = "";
    let next = null;
    if (!clear) {
      const p5 = parsePercent(fiveHour, "5-hour");
      if (p5.error) {
        error = p5.error;
        return;
      }
      const pw = parsePercent(weekly, "Weekly");
      if (pw.error) {
        error = pw.error;
        return;
      }
      const pm = parsePercent(monthly, "Monthly");
      if (pm.error) {
        error = pm.error;
        return;
      }
      if (p5.value > 0 || pw.value > 0 || pm.value > 0) {
        next = { five_hour: p5.value, weekly: pw.value, monthly: pm.value, mode };
      }
    }
    busy = true;
    try {
      await saveAccountStopRule(kind, id, next);
      closeDialog(ID);
    } finally {
      busy = false;
    }
  }

  function onKey(event, combo) {
    if (combo === "Enter") {
      save(false);
      return true;
    }
    return false;
  }
</script>

<Sheet id={ID} title={name ? `Stop rule — ${name}` : "Stop rule"} width="small" {help} {onKey}>
  <p class="hint">Refuse to run on this account when remaining usage is at or below:</p>

  <div class="lines">
    <label class="line">
      <span>5-hour left ≤</span>
      <span class="input-wrap"><input type="text" inputmode="numeric" bind:value={fiveHour} placeholder="off" aria-label="5-hour stop percent" /><span>%</span></span>
    </label>
    <label class="line">
      <span>Weekly left ≤</span>
      <span class="input-wrap"><input type="text" inputmode="numeric" bind:value={weekly} placeholder="off" aria-label="Weekly stop percent" /><span>%</span></span>
    </label>
    <label class="line">
      <span>Monthly left ≤</span>
      <span class="input-wrap"><input type="text" inputmode="numeric" bind:value={monthly} placeholder="off" aria-label="Monthly stop percent" /><span>%</span></span>
    </label>
    <div class="line">
      <span>Block when</span>
      <span class="seg" role="radiogroup" aria-label="Block when">
        <button type="button" class="seg-btn" role="radio" aria-checked={mode === "any"} onclick={() => (mode = "any")}>Any limit hits</button>
        <button type="button" class="seg-btn" role="radio" aria-checked={mode === "all"} onclick={() => (mode = "all")}>All limits hit</button>
      </span>
    </div>
  </div>

  {#if error}<p class="error">{error}</p>{/if}

  <div class="actions" class:saving={busy}>
    <Buttons
      buttons={[
        { id: "save", label: busy ? "Saving…" : "Save", disabled: busy },
        { id: "clear", label: "Clear", disabled: busy },
        { id: "cancel", label: "Cancel", disabled: busy },
      ]}
      selected="save"
      onPress={(btn) => (btn === "save" ? save(false) : btn === "clear" ? save(true) : closeDialog(ID))}
    />
  </div>
</Sheet>

<style>
  .hint {
    margin: 0 0 calc(12 * var(--px));
    font: var(--t-small);
    color: var(--slate);
  }
  .lines {
    display: flex;
    flex-direction: column;
  }
  .line {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: calc(12 * var(--px));
    padding: calc(8 * var(--px)) 0;
    border-bottom: 1px solid var(--rule-faint);
    font: var(--t-item);
    color: var(--ink);
  }
  .input-wrap {
    display: inline-flex;
    align-items: center;
    gap: calc(6 * var(--px));
    font: var(--t-small);
    color: var(--slate);
  }
  .input-wrap input {
    box-sizing: border-box;
    width: calc(64 * var(--px));
    height: calc(32 * var(--px));
    padding: 0 calc(8 * var(--px));
    border: 1px solid var(--rule-control);
    background: var(--paper);
    font: var(--t-field);
    color: var(--ink);
    text-align: right;
  }
  .input-wrap input:focus-visible,
  .seg-btn:focus-visible {
    outline: 1px solid var(--vermilion);
    outline-offset: calc(2 * var(--px));
  }
  .seg {
    display: inline-flex;
    border: 1px solid var(--rule-control);
  }
  .seg-btn {
    height: calc(32 * var(--px));
    padding: 0 calc(10 * var(--px));
    border: 0;
    background: var(--control-rest);
    font: var(--t-small);
    color: var(--slate);
    cursor: pointer;
  }
  .seg-btn + .seg-btn {
    border-left: 1px solid var(--rule-control);
  }
  .seg-btn[aria-checked="true"] {
    background: var(--band);
    color: var(--ink);
  }
  .error {
    margin: calc(10 * var(--px)) 0 0;
    font: var(--t-small);
    color: var(--vermilion);
  }
  .actions {
    margin-top: calc(18 * var(--px));
  }
  .actions.saving {
    opacity: 0.65;
  }
</style>
