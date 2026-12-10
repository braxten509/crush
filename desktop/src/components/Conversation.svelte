<script>
  // The middle column (desktop-design 2.1): the chat's head, the timeline on
  // its rail (or a start screen in its place), the notice line over the
  // timeline's bottom, the tray, the composer, and the strip under it while
  // the right panel is hidden (the meters) or the phone shares the shown chat
  // (REMOTE). Every listed chat's timeline stays drawn under the shown one
  // (TimelineStack). Each part is drawn by its own piece; this shell only places
  // them.
  import ChatHead from "./ChatHead.svelte";
  import Composer from "./composer/Composer.svelte";
  import Tray from "./composer/Tray.svelte";
  import NoticeLine from "./NoticeLine.svelte";
  import MeterStrip from "./panel/MeterStrip.svelte";
  import Rule from "./Rule.svelte";
  import LockedPage from "./LockedPage.svelte";
  import Landing from "./start/Landing.svelte";
  import Opening from "./start/Opening.svelte";
  import Rail from "./timeline/Rail.svelte";
  import TimelineStack from "./timeline/TimelineStack.svelte";
  import { messages } from "../lib/stores/messages.svelte.js";
  import { shownShare } from "../lib/remote/store.svelte.js";
  import { lockHidden, sessions } from "../lib/stores/sessions.svelte.js";
  import { metersUnderField } from "../lib/stores/ui.svelte.js";
  import { screen } from "./start/start.svelte.js";

  const sessionId = $derived(sessions.currentId);
  const remote = $derived(Boolean(shownShare()));
  const session = $derived(sessions.byId[sessions.currentId] ?? null);
  // The head shows only for a chat or an opening chat; when no chat is
  // selected the panel stays empty (no wordmark, no init/onboarding screen).
  const headed = $derived(["chat", "opening"].includes(screen()));
  // The rail draws under the shown chat once its messages are in.
  const chatShown = $derived(Boolean(sessionId) && !sessions.opening && messages.bySession[sessionId]?.status === "ready");
  let column = $state(null);
  // A locked chat (owner, 2026-11-03) shows the locked page in place of its
  // timeline and composer; its messages are in the vault.
  const locked = $derived(Boolean(sessionId) && !sessions.opening && lockHidden(sessionId));
</script>

<main class="conversation" bind:this={column} aria-label={session?.title || "Conversation"}>
  {#if headed}
    <ChatHead {session} />
  {/if}

  <!-- The start screens show themselves in the timeline's place when they apply (P3.9). -->
  <Landing />
  <Opening />
  <!-- The rail is drawn before the chats, so their keys cover it (owner,
       2026-10-22: the line ran through the "A" boxes). -->
  {#if column}<Rail {column} shown={chatShown} />{/if}
  <div class="middle">
    <TimelineStack {sessionId} />
    {#if locked}<LockedPage {session} />{/if}
  </div>

  <NoticeLine />
  {#if sessionId && !locked}
    <Tray />

    <Rule marks="both" class="above-composer" />

    <Composer {sessionId} />
    {#if metersUnderField() || remote}<MeterStrip meters={metersUnderField()} {remote} />{/if}
  {/if}
</main>

<style>
  /* The timelines' box, with the locked page over it when the chat is
     locked; the timelines stay drawn under it. */
  .middle {
    position: relative;
    flex: 1;
    min-height: 0;
    display: flex;
    flex-direction: column;
  }
  /* Vertical positions follow the approved picture at 12/12 (column top = 0). */
  .conversation {
    position: relative;
    display: flex;
    flex-direction: column;
    min-width: 0;
    min-height: 0;
  }

  .conversation :global(.rule.under-head),
  .conversation :global(.rule.above-composer) {
    flex: none;
    z-index: 1;
  }
</style>
