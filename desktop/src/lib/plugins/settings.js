// SET's registrations (desktop-design-5-6 2.12, 2.13; loaded by
// lib/plugins.js): the dialogs `settings`, `autocompact`, `auto_background`, `memory_limit`,
// `subagent_instructions` and `notifications`; the actions `sidebar.toggle`,
// `composer.focusOnly`, `thoughtline.toggle` and `cpus.toggle` (the
// palette's entries and the Settings switches).
import AccountStopRule from "../../components/settings/AccountStopRule.svelte";
import AutoBackground from "../../components/settings/AutoBackground.svelte";
import AutoCompact from "../../components/settings/AutoCompact.svelte";
import MemoryLimit from "../../components/settings/MemoryLimit.svelte";
import NotificationStyle from "../../components/settings/NotificationStyle.svelte";
import Settings from "../../components/settings/Settings.svelte";
import SubagentInstructions from "../../components/settings/SubagentInstructions.svelte";
import { registerAction } from "../actions.js";
import { registerDialog } from "../dialogs.js";
import { openSettings, setSettingsPage } from "../settings/page.svelte.js";
import { toggleAgentCpus, toggleComposerFocusOnly, toggleSidebar, toggleThoughtLine } from "../settings/store.svelte.js";

// Settings is a page in the middle column (owner, 2026-10-19), not a sheet.
setSettingsPage(Settings);
registerDialog("settings", Settings, { open: (props) => openSettings(props?.section ?? null) });
registerDialog("account_stop_rule", AccountStopRule);
registerDialog("autocompact", AutoCompact);
registerDialog("auto_background", AutoBackground);
registerDialog("memory_limit", MemoryLimit);
registerDialog("subagent_instructions", SubagentInstructions);
registerDialog("notifications", NotificationStyle);

registerAction({ id: "sidebar.toggle", title: "Toggle right panel", run: toggleSidebar });
registerAction({ id: "composer.focusOnly", title: "Keep focus on composer", run: toggleComposerFocusOnly });
registerAction({ id: "thoughtline.toggle", title: "Hide thought line", run: toggleThoughtLine });
registerAction({ id: "cpus.toggle", title: "Run AI work on CPU half 2", run: toggleAgentCpus });
