<script>
  // The right column (SIDE-005, D12; owner, 2026-10-19): the usage meters
  // (context, then the agent's usage windows or the chat's cost), then a
  // scrolling body: the folder, the to-do list, the background work and the
  // servers (owner, 2026-10-19; visuals are drawn in the chat now). No files,
  // LSP, MCP or skills: the model button has the model. Everything comes from the stores (design 1.5.3); the panel takes
  // no props. App.svelte hides it (D11, or its own switch).
  //
  // Focus (SIDE-012): → or l from the timeline, or a click, focuses the body
  // (lib/plugins/panel.js has the keys); the body's scrollbar is the app's
  // plain one (app.css) and shows whenever the body is too full (owner, 2026-10-26). With composer_focus_only a click
  // leaves focus in the field and the wheel still scrolls the body on hover.
  import { setFocus, setPanelShown, ui } from "../lib/stores/ui.svelte.js";
  import { ws } from "../lib/stores/workspace.svelte.js";
  import Meters from "./panel/Meters.svelte";
  import { panel, setPanelBody, toField } from "./panel/panel.svelte.js";
  import BackgroundPanel from "./panel/BackgroundPanel.svelte";
  import AccountMeters from "./panel/AccountMeters.svelte";
  import ServersPanel from "./panel/ServersPanel.svelte";
  import UpdateFoot from "./panel/UpdateFoot.svelte";
  import TodoPanel from "./panel/TodoPanel.svelte";
  import Icon from "./Icon.svelte";
  import Rule from "./Rule.svelte";

  const focusOnly = $derived(ws.config?.options?.tui?.composer_focus_only === true);

  let aside = $state();
  let body = $state();
  $effect(() => {
    setPanelBody(body);
    return () => setPanelBody(null);
  });

  // Hidden with focus inside (SIDE-002): focus goes to the field. App asks
  // the composer first; this covers a field that did not take it.
  $effect(() => () => {
    panel.focused = false;
    if (ui.focus === "panel") toField(aside);
  });

  function focusIn() {
    panel.focused = true;
    setFocus("panel");
  }
  function focusOut(event) {
    panel.focused = aside.contains(event.relatedTarget);
  }

  // A click on the panel's words (not a control) focuses the body. Inside the
  // body the browser already does, as the body is click-focusable.
  function click(event) {
    if (focusOnly || !body || event.button !== 0) return;
    if (event.target.closest?.("button, a, input, textarea, [tabindex]")) return;
    if (String(globalThis.getSelection?.() ?? "")) return;
    body.focus({ preventScroll: true });
  }

  // composer_focus_only: a press never takes focus from the field; clicks
  // still work.
  function down(event) {
    if (focusOnly) event.preventDefault();
  }

</script>

<!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_noninteractive_element_interactions -->
<aside
  class="panel"
  aria-label="Usage and work"
  data-probe="panel"
  bind:this={aside}
  onfocusin={focusIn}
  onfocusout={focusOut}
  onclick={click}
  onmousedown={down}
>

  <Meters />

  <Rule class="under-usage" />

  <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
  <div
    class="body"
    tabindex="-1"
    role="region"
    aria-label="Work"
    bind:this={body}
  >
    <AccountMeters />
    <TodoPanel />
    <BackgroundPanel />
    <ServersPanel />
  </div>

  <UpdateFoot />
</aside>

<style>
  /* Vertical positions follow the approved picture at 12/12 (column top = 0). */
  /* Coming and going, the panel slides from and to the right (App.svelte). */
  .panel {
    --usage-edge-offset: calc(-6 * var(--px));
    position: relative;
    display: flex;
    flex-direction: column;
    container-type: inline-size;
    min-width: 0;
    min-height: 0;
    overflow: hidden;
    padding: calc(26 * var(--px)) calc(19 * var(--px)) 0 calc(26 * var(--px));
  }

  /* The meters lead the column now that PROJECT is gone. */
  .panel :global(.usage-wrap) {
    margin-top: 0;
  }

  .panel :global(.rule.under-usage) {
    margin: calc(22 * var(--px)) 0 0 var(--usage-edge-offset);
  }

  /* The last meter row already contains its own bottom spacing. */
  .panel:has(:global(.usage.ruled)) :global(.rule.under-usage) {
    margin-top: 0;
  }

  /* The body runs to the panel's edges, so its scrollbar sits in the right
     gutter, outside the rows, and the reveal mark has room in the left one. */
  .body {
    flex: 1;
    min-height: 0;
    overflow-x: hidden;
    overflow-y: auto;
    margin: 0 calc(-19 * var(--px)) 0 calc(-26 * var(--px));
    padding: calc(22 * var(--px)) calc(19 * var(--px)) calc(26 * var(--px)) calc(26 * var(--px));
    display: flex;
    flex-direction: column;
    gap: calc(24 * var(--px));
  }
  .body:focus-visible {
    outline-offset: -1px;
  }

</style>
