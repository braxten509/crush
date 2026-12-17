package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The shared memory is one folder of memory files that every agent the
// user runs reads and writes. Every CLI receives its index and writing rules
// from Crush, independently of the CLI's native memory settings.

const memoryIndexLimit = 25_000 // what Claude Code loads of MEMORY.md

// essentialLimit caps the full text of essential memories sent per turn.
const essentialLimit = 12_000

func memoryDir() string {
	if dir := os.Getenv("XDG_DATA_HOME"); dir != "" {
		return filepath.Join(dir, "agent-memory")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "agent-memory")
}

// sharedMemoryEnv sets the shared memory for one Crush process: "off" leaves
// it out, "readonly" gives every agent the sub-agents' read-only version (for
// runs that must not change what other agents remember, like benchmarks).
const sharedMemoryEnv = "CRUSH_SHARED_MEMORY"

func sharedMemoryOff() bool      { return os.Getenv(sharedMemoryEnv) == "off" }
func sharedMemoryReadOnly() bool { return os.Getenv(sharedMemoryEnv) == "readonly" }

// Keep the session index separate from the notes refreshed on every turn.
type memoryPrompt struct {
	index     string
	essential string
}

func (m memoryPrompt) prefix(includeIndex bool) string {
	if !includeIndex {
		return m.essential
	}
	if m.essential == "" {
		return m.index
	}
	return m.index + "\n\n" + m.essential
}

// memoryInstructions tells a CLI where the shared memory is, what's in it
// and how to add to it. Sub-agents only read it. It's empty when there is
// no memory yet, or when CRUSH_SHARED_MEMORY=off.
func memoryInstructions(workingDir string, subAgent bool) memoryPrompt {
	if testing.Testing() || sharedMemoryOff() {
		return memoryPrompt{}
	}
	return formatMemoryInstructions(memoryDir(), workingDir, subAgent)
}

func formatMemoryInstructions(dir, workingDir string, subAgent bool) memoryPrompt {
	data, err := os.ReadFile(filepath.Join(dir, "MEMORY.md"))
	if err != nil {
		return memoryPrompt{}
	}
	scope := newMemoryScope(workingDir)
	index, allowed := scope.filter(string(data))
	var hidden map[string]bool
	if subAgent {
		hidden = make(map[string]bool)
	}
	essential := essentialMemories(dir, essentialLimit, allowed, scope, hidden)
	if len(hidden) > 0 {
		var visible strings.Builder
		for line := range strings.SplitAfterSeq(index, "\n") {
			link := memoryLink.FindStringSubmatch(strings.TrimSpace(line))
			if link == nil || !hidden[filepath.Base(link[1])] {
				visible.WriteString(line)
			}
		}
		index = withoutHiddenLinks(visible.String(), hidden)
		essential = withoutHiddenLinks(essential, hidden)
	}
	if len(index) > memoryIndexLimit {
		index = index[:strings.LastIndexByte(index[:memoryIndexLimit], '\n')+1]
	}
	write := memoryWriteRules
	if subAgent || sharedMemoryReadOnly() {
		write = "The memory is read-only for you: don't write to it. If you learn something worth remembering, say so in your final report."
	}
	instructions := fmt.Sprintf(`<shared_memory>
You share a persistent, file-based memory with the other agents the user runs (Claude Code and every agent CLI in Crush). It lives in %s. The general and current project entries from its index, MEMORY.md, are below, one line per memory file.

Read a memory file when its line looks relevant to the task. Follow feedback memories as the user's standing instructions. Memories reflect what was true when they were written: if one names a file, function or flag, check it still exists before relying on it.

%s

<MEMORY.md>
%s
</MEMORY.md>
</shared_memory>`, dir, write, index)
	return memoryPrompt{index: instructions, essential: essential}
}

// A visible note may point to a main-only note, including one read later.
var memoryReference = regexp.MustCompile(`\[\[([^]\n]+)\]\]|\[[^]\n]*\]\(([^()\n]+\.md)\)`)

func withoutHiddenLinks(text string, hidden map[string]bool) string {
	return memoryReference.ReplaceAllStringFunc(text, func(link string) string {
		match := memoryReference.FindStringSubmatch(link)
		name := match[2]
		if match[1] != "" {
			name, _, _ = strings.Cut(match[1], "|")
			name, _, _ = strings.Cut(name, "#")
			name = strings.TrimSuffix(name, ".md") + ".md"
		}
		if hidden[filepath.Base(name)] {
			return ""
		}
		return link
	})
}

// essentialMemories includes applicable memories marked essential up to limit
// bytes. One that doesn't fit is only named, so the agent knows to read it.
func essentialMemories(dir string, limit int, allowed map[string]bool, scope memoryScope, hidden map[string]bool) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var b strings.Builder
	var skipped []string
	for _, e := range entries {
		if e.IsDir() || e.Name() == "MEMORY.md" || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		if include, indexed := allowed[e.Name()]; indexed && !include {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		body, essential, mainOnly := memoryBody(string(data))
		if hidden != nil && mainOnly {
			hidden[e.Name()] = true
			continue
		}
		if err != nil || !essential {
			continue
		}
		if strings.Contains(body, "## Project:") {
			body, _ = scope.filter(body)
			if strings.TrimSpace(body) == "" {
				continue
			}
		}
		part := fmt.Sprintf("<memory file=%q>\n%s\n</memory>\n", e.Name(), body)
		if b.Len()+len(part) > limit {
			skipped = append(skipped, e.Name())
			continue
		}
		b.WriteString(part)
	}
	if b.Len() == 0 && len(skipped) == 0 {
		return ""
	}
	out := "Follow these essential memories in the current project.\n<essential_memories>\n" + b.String()
	if len(skipped) > 0 {
		out += "Also essential, read before you start: " + strings.Join(skipped, ", ") + " (in the memory folder).\n"
	}
	return out + "</essential_memories>"
}

// Read flags independently so an ordinary note can also be main-only.
// Match only the header. Older notes can contain unquoted colons in descriptions.
func memoryBody(memory string) (body string, essential, mainOnly bool) {
	header, ok := strings.CutPrefix(memory, "---\n")
	if !ok {
		return "", false, false
	}
	front, body, ok := strings.Cut(header, "\n---\n")
	if !ok {
		return "", false, false
	}
	for line := range strings.SplitSeq(front, "\n") {
		switch strings.TrimSpace(line) {
		case "essential: true":
			essential = true
		case "main_only: true":
			mainOnly = true
		}
	}
	return strings.TrimSpace(body), essential, mainOnly
}

const memoryWriteRules = `Save a memory when you learn something worth keeping across sessions, or when the user asks you to remember something:
- user: who the user is, their role, expertise and preferences.
- feedback: guidance on how to work, both corrections and approaches they confirmed. State the rule, then **Why:** and **How to apply:** lines.
- project: ongoing work, goals or constraints the code doesn't show. Write dates as absolute dates.
- reference: pointers to outside resources (URLs, dashboards, tickets).
Don't save what the code, git history, CLAUDE.md or AGENTS.md already record, or what only matters to this conversation.

Each memory is one file holding one fact, with this frontmatter:
---
name: <short-kebab-case-slug>
description: <one-line summary, used to decide relevance>
metadata:
  type: user | feedback | project | reference
---
<the fact; link related memories with [[their-name]]>

Add "  essential: true" under metadata only when the user marks a rule as must-follow. Crush sends these notes every turn within a size limit, so keep them short.
Add "  main_only: true" under metadata to keep any note and its index entry out of helper prompts.

Before saving, check for a file that already covers it and update that one instead; delete memories that turn out to be wrong. After writing a file, add a one-line pointer to MEMORY.md under the right section ("General", or "Project: <path>" for project-only facts): - [Title](file.md) — hook. In a general memory, put project-specific details under a "## Project: <path>" heading. Never put memory content in MEMORY.md itself.`
