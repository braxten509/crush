// Package selfupdate keeps this fork of Crush on upstream's stable releases.
// An AI agent checks each upstream change in a release before it is merged
// and brings in only the ones that benefit the fork (see [ReviewPrompt]).
// The merge is then built and tested in the fork's checkout and installed
// only after the user agrees. Failing builds and tests also go to the agent
// (see [FixPrompt]); everything else is mechanical.
package selfupdate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/crush/internal/cliupdate"
	"github.com/charmbracelet/crush/internal/update"
	"github.com/charmbracelet/crush/internal/version"
)

const module = "module github.com/charmbracelet/crush"

const upstreamURL = "https://github.com/charmbracelet/crush.git"

// ErrDirty means changes remain after the update saved the checkout, or
// new changes arrived before the build. They must not enter an unrecorded build.
var ErrDirty = errors.New("the Crush checkout has uncommitted changes")

// Release is a stable upstream release newer than the running fork.
type Release struct {
	Tag     string // e.g. v0.97.1
	Current string // the upstream release the running build is based on
	Dir     string // the fork checkout
}

// Dir returns the fork checkout this build came from, or "" when there is
// none (an upstream build, or the checkout is gone).
func Dir() string {
	for _, dir := range []string{version.SourceDir, defaultDir()} {
		if dir != "" && isFork(dir) {
			return dir
		}
	}
	return ""
}

func defaultDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "dev", "crush")
}

func isFork(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil || !strings.HasPrefix(string(data), module+"\n") {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// Check returns the latest stable upstream release when it is newer than
// the running build. Upstream's "latest" release never includes nightly or
// pre-release builds.
func Check(ctx context.Context, dir string) (*Release, error) {
	latest, err := update.Default.Latest(ctx)
	if err != nil {
		return nil, err
	}
	current, err := currentBase(ctx, dir)
	if err != nil {
		return nil, err
	}
	if !cliupdate.Newer(latest.TagName, current) {
		return nil, nil
	}
	return &Release{Tag: latest.TagName, Current: current, Dir: dir}, nil
}

// currentBase is the upstream release the running build is based on. Fork
// builds carry it in their version ("v0.97.1-local.20261003-…"); other
// builds use the newest release tag in the checkout's history.
func currentBase(ctx context.Context, dir string) (string, error) {
	if base, _, ok := strings.Cut(version.Version, "-local"); ok && strings.HasPrefix(base, "v") {
		return base, nil
	}
	return MergedTag(ctx, dir)
}

// MergedTag identifies the stable release already in the checkout. Building
// a resolved merge must not depend on GitHub or the running binary's version.
func MergedTag(ctx context.Context, dir string) (string, error) {
	out, err := git(ctx, dir, "describe", "--tags", "--abbrev=0", "--match", "v[0-9]*", "--exclude", "*-*", "HEAD")
	if err != nil {
		return "", fmt.Errorf("cannot tell which release the fork is on: %w", err)
	}
	return out, nil
}

// Prepare readies the checkout for the release without merging it: local
// changes are committed, the fork's published changes are pulled in, and the
// release is downloaded. It returns the files that clash when the fork sync
// clashes or an earlier merge is unfinished; that merge is left in progress
// for the agent. Only the agent merges the release, after checking upstream's
// changes (see [ReviewPrompt]).
func Prepare(ctx context.Context, dir, tag string) (clashes []string, err error) {
	if MergeInProgress(ctx, dir) {
		return unmerged(ctx, dir), nil
	}
	if err := requireForkRemote(ctx, dir); err != nil {
		return nil, err
	}
	if status, err := git(ctx, dir, "status", "--porcelain"); err != nil {
		return nil, err
	} else if status != "" {
		if _, err := git(ctx, dir, "add", "-A"); err != nil {
			return nil, fmt.Errorf("cannot save local changes before updating: %w", err)
		}
		if _, err := git(ctx, dir, "commit", "-m", "Save local changes before updating Crush to "+tag); err != nil {
			return nil, fmt.Errorf("cannot commit local changes before updating: %w", err)
		}
		if status, err := git(ctx, dir, "status", "--porcelain"); err != nil {
			return nil, err
		} else if status != "" {
			return nil, ErrDirty
		}
	}
	// Fetch the release first so an agent can finish both merges if bringing
	// in the fork's published changes needs conflict resolution.
	if _, err := git(ctx, dir, "fetch", "--quiet", "--no-tags", upstreamURL, "tag", tag); err != nil {
		return nil, fmt.Errorf("cannot download %s: %w", tag, err)
	}
	// A saved local commit and new published commits may both exist. An
	// ordinary merge preserves both histories without rebasing either one.
	if _, err := git(ctx, dir, "pull", "--no-rebase", "--no-edit", "--ff", "--quiet"); err != nil {
		if clashes := unmerged(ctx, dir); len(clashes) > 0 {
			return clashes, nil
		}
		return nil, fmt.Errorf("cannot update the checkout from GitHub: %w", err)
	}
	return nil, nil
}

// Merged reports whether the release is already part of the checkout.
func Merged(ctx context.Context, dir, tag string) bool {
	_, err := git(ctx, dir, "merge-base", "--is-ancestor", tag, "HEAD")
	return err == nil
}

// requireForkRemote prevents the fork sync from pulling unreleased upstream
// changes when the checkout accidentally tracks Charm's main branch.
func requireForkRemote(ctx context.Context, dir string) error {
	branch, err := git(ctx, dir, "branch", "--show-current")
	if err != nil {
		return err
	}
	remote, err := git(ctx, dir, "config", "--get", "branch."+branch+".remote")
	if err != nil {
		return fmt.Errorf("cannot identify the fork's tracked remote: %w", err)
	}
	if remote == "." {
		return nil
	}
	rawURL, err := git(ctx, dir, "config", "--get", "remote."+remote+".url")
	if err != nil {
		return err
	}
	if strings.HasPrefix(rawURL, "git@github.com:") {
		rawURL = "ssh://git@github.com/" + strings.TrimPrefix(rawURL, "git@github.com:")
	}
	parsed, err := url.Parse(rawURL)
	if err == nil && strings.EqualFold(parsed.Hostname(), "github.com") &&
		strings.EqualFold(strings.TrimSuffix(strings.TrimRight(parsed.Path, "/"), ".git"), "/charmbracelet/crush") {
		return errors.New("this branch tracks the official Crush repository; set its tracked remote to your fork before updating")
	}
	return nil
}

// MergeInProgress reports whether a merge waits for its clashes to be fixed.
func MergeInProgress(ctx context.Context, dir string) bool {
	_, err := git(ctx, dir, "rev-parse", "-q", "--verify", "MERGE_HEAD")
	return err == nil
}

func unmerged(ctx context.Context, dir string) []string {
	out, _ := git(ctx, dir, "diff", "--name-only", "--diff-filter=U")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// state records a build that passed its tests and waits to be installed.
type state struct {
	Tag     string    `json:"tag"`
	Version string    `json:"version"`
	Head    string    `json:"head"`
	Binary  string    `json:"binary"`
	BuiltAt time.Time `json:"built_at"`
}

// Build compiles the merged checkout and runs every test. The output of a
// failed step is returned with the error. A passing build is staged for
// [Install].
func Build(ctx context.Context, dir, tag string, log io.Writer) error {
	if MergeInProgress(ctx, dir) {
		return errors.New("the merge still has unresolved clashes")
	}
	if _, err := git(ctx, dir, "merge-base", "--is-ancestor", tag, "HEAD"); err != nil {
		return fmt.Errorf("%s is not merged into the checkout yet", tag)
	}
	if status, err := git(ctx, dir, "status", "--porcelain"); err != nil {
		return err
	} else if status != "" {
		return ErrDirty
	}
	head, err := git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	stateDir, err := updateDir()
	if err != nil {
		return err
	}
	binary := filepath.Join(stateDir, "crush")
	ver := tag + "-local." + time.Now().Format("20060102") + "-fork"
	ldflags := fmt.Sprintf("-X github.com/charmbracelet/crush/internal/version.Version=%s -X github.com/charmbracelet/crush/internal/version.SourceDir=%s", ver, dir)
	fmt.Fprintf(log, "Building %s…\n", ver)
	if err := run(ctx, dir, log, "go", "build", "-buildvcs=false", "-ldflags", ldflags, "-o", binary, "."); err != nil {
		return fmt.Errorf("the build failed: %w", err)
	}
	fmt.Fprintln(log, "Running the tests…")
	testCtx, cancel := context.WithTimeout(ctx, 25*time.Minute)
	defer cancel()
	if err := run(testCtx, dir, log, testCommand(dir)...); err != nil {
		return fmt.Errorf("tests failed: %w", err)
	}
	return saveState(state{Tag: tag, Version: ver, Head: head, Binary: binary, BuiltAt: time.Now()})
}

// testCommand runs the suite through systemd-run when it is available:
// Crush's file watcher refuses nested watchers, so tests that start one fail
// inside a command Crush is watching.
func testCommand(dir string) []string {
	test := []string{"go", "test", "./..."}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return test
	}
	cmd := []string{"systemd-run", "--user", "--wait", "--pipe", "--collect", "--quiet", "-p", "RuntimeMaxSec=1500", "-p", "WorkingDirectory=" + dir}
	for _, name := range []string{"PATH", "HOME", "GOPATH", "GOCACHE", "GOMODCACHE", "GOFLAGS"} {
		if value, ok := os.LookupEnv(name); ok {
			cmd = append(cmd, "-E", name+"="+value)
		}
	}
	return append(cmd, test...)
}

// Staged returns the version of a tested build of tag that is ready to
// install, or "" when there is none for the checkout's current state.
func Staged(ctx context.Context, dir, tag string) string {
	s, err := loadState()
	if err != nil || s.Tag != tag {
		return ""
	}
	head, err := git(ctx, dir, "rev-parse", "HEAD")
	if err != nil || head != s.Head {
		return ""
	}
	if status, err := git(ctx, dir, "status", "--porcelain"); err != nil || status != "" {
		return ""
	}
	if _, err := os.Stat(s.Binary); err != nil {
		return ""
	}
	return s.Version
}

// Install replaces the running Crush with the staged build, keeping a copy
// of the old one, then publishes the merge to the fork on GitHub. A failed
// upload doesn't undo the install; it is returned as pushErr.
func Install(ctx context.Context, dir string) (installed string, pushErr, err error) {
	s, err := loadState()
	if err != nil {
		return "", nil, errors.New("there is no tested build to install")
	}
	if Staged(ctx, dir, s.Tag) == "" {
		return "", nil, errors.New("the checkout changed after the tested build; commit the new changes, then build again")
	}
	target, err := installedBinary()
	if err != nil {
		return "", nil, err
	}
	if home, err := os.UserHomeDir(); err == nil {
		backups := filepath.Join(home, ".local", "state", "crush", "binary-backups")
		if err := os.MkdirAll(backups, 0o755); err == nil {
			_ = copyFile(target, filepath.Join(backups, "crush-before-"+s.Tag+"-"+time.Now().Format("20060102-150405")))
		}
	}
	// Replace by renaming, so running Crush processes keep their binary.
	next := target + ".update"
	if err := copyFile(s.Binary, next); err != nil {
		return "", nil, err
	}
	if err := os.Rename(next, target); err != nil {
		_ = os.Remove(next)
		return "", nil, err
	}
	_ = os.Remove(statePath())
	if _, err := git(ctx, dir, "push", "--quiet"); err != nil {
		pushErr = fmt.Errorf("couldn't upload to GitHub: %w", err)
	}
	return s.Version, pushErr, nil
}

func installedBinary() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	exe = strings.TrimSuffix(exe, " (deleted)")
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe, nil
}

// ReviewPrompt asks an AI agent to check every upstream change in the
// release before merging it, merge only the ones that benefit the fork,
// record its choices in the file at review, and build and test the result.
// clashes lists the files of an unfinished merge found before it starts.
func ReviewPrompt(tag string, clashes []string, review string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "This checkout is a fork of Crush with many features of its own. Upstream released %s. Check upstream's changes BEFORE merging them, and bring in only the ones that benefit the fork. Never drop a fork feature.\n\n", tag)
	b.WriteString(noTerminalInterface)
	if len(clashes) > 0 {
		fmt.Fprintf(&b, "First: a merge is already in progress, with clashes in: %s. If `git rev-parse MERGE_HEAD` is not %s, it is the sync with the fork's published changes: resolve it so both sides survive, `git add` the files and `git commit --no-edit`. If it is %s itself, an earlier review was interrupted: read %s if it exists and carry on from step 3.\n\n", strings.Join(clashes, ", "), tag, tag, review)
	}
	fmt.Fprintf(&b, "1. Review. List upstream's changes the fork does not have yet: `git log --no-merges --reverse --format='%%h %%s' HEAD..%s`. For each one, read its diff (`git show <sha>`) and the fork code it touches, then decide:\n", tag)
	b.WriteString("   - Keep it when it benefits the fork: bug, crash, security, provider, sign-in, model-list, speed and dependency fixes, and improvements to parts the fork uses.\n")
	b.WriteString("   - Keep changes that do not affect the app (CLA signatures, CI, docs, tests of kept code): skipping them only makes later merges clash.\n")
	b.WriteString("   - Skip it when it duplicates or fights a fork feature (the fork has its own sub-agents through `crush spawn`, question form through `crush ask`, chat skill switches, background row, Ctrl+B backgrounding, desktop app and server routes), or adds a feature the fork does not use.\n")
	b.WriteString("   - When unsure, keep it. When a kept change needs a skipped one, keep both.\n")
	fmt.Fprintf(&b, "2. Write your choices to %s, one line per change, exactly `- keep <sha> <subject>: <reason>` or `- skip <sha> <subject>: <reason>`.\n", review)
	fmt.Fprintf(&b, "3. Merge without committing: `git merge --no-ff --no-commit %s`. Resolve every clash so the fork's behavior and every kept change survive. Then take each skipped change back out of the merge (for example `git show <sha> | git apply -R --3way`, or by hand when later changes touched the same lines), leaving the fork's own code as it was.\n", tag)
	fmt.Fprintf(&b, "4. Commit the merge: `git commit -m \"Merge upstream Crush %s\" -m \"<Kept N upstream changes and skipped M. Then one line per skipped change with its reason.>\"`. %s must end up an ancestor of HEAD, so later updates do not offer the skipped changes again.\n", tag, tag)
	b.WriteString("5. Run `crush self-update build`. It builds Crush and runs every test. If anything fails, fix it, commit, and run it again until it passes.\n\n")
	b.WriteString(promptRules)
	return b.String()
}

// FixPrompt asks an AI agent to finish an update whose release is already
// merged: resolving clashes, or making a failing build or test suite pass.
func FixPrompt(tag string, clashes []string, failure string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "This checkout is a fork of Crush. It is being updated to upstream's stable release %s so the fork gets upstream's changes while keeping every fork feature.\n\n", tag)
	b.WriteString(noTerminalInterface)
	if len(clashes) > 0 {
		fmt.Fprintf(&b, "The update to %s stopped with a merge in progress and clashes in: %s.\n\n", tag, strings.Join(clashes, ", "))
		b.WriteString("1. Resolve every clash so both the fork's behavior and upstream's change survive. Read both sides and the surrounding code; never drop a fork feature. Then `git add` the files and `git commit --no-edit` to finish the merge.\n")
	} else {
		fmt.Fprintf(&b, "The merge is done, but `crush self-update build` failed:\n\n```\n%s\n```\n\n", lastLines(failure, 60))
		b.WriteString("1. Find the cause and fix it, keeping both the fork's behavior and upstream's change. Commit the fixes.\n")
	}
	b.WriteString("2. Run `crush self-update build`. It builds Crush and runs every test. If anything fails, fix it, commit, and run it again until it passes.\n\n")
	b.WriteString(promptRules)
	return b.String()
}

// noTerminalInterface tells the merging agent that the fork removed
// upstream's terminal interface on purpose.
const noTerminalInterface = "The fork has no terminal interface: Crush Desktop is its only app, and `crush` without a command opens it. Upstream's terminal UI (internal/ui, except internal/ui/styles, internal/ui/diffview and internal/ui/xchroma, which the engine's themes use) and the code that starts it were deleted on purpose. When upstream changes a file the fork deleted, keep it deleted (`git rm` it while resolving); bring a change's effect into the engine or Crush Desktop only when the fork needs it.\n\n"

const promptRules = "Never discard work, reset, rebase, force-push or rewrite history, and leave the working tree clean. Do not install or push: Crush asks the user once you are done. End with a short, plain summary of what you changed."

// ReviewPath is where the agent records which upstream changes in tag it
// kept and skipped.
func ReviewPath(tag string) string {
	return filepath.Join(filepath.Dir(statePath()), "review-"+tag+".md")
}

// ReviewSummary counts the kept and skipped changes in tag's review. ok is
// false when there is no review.
func ReviewSummary(tag string) (kept, skipped int, ok bool) {
	data, err := os.ReadFile(ReviewPath(tag))
	if err != nil {
		return 0, 0, false
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(line, "- keep "):
			kept++
		case strings.HasPrefix(line, "- skip "):
			skipped++
		}
	}
	return kept, skipped, true
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func updateDir() (string, error) {
	dir := filepath.Dir(statePath())
	return dir, os.MkdirAll(dir, 0o755)
}

func statePath() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "crush", "update", "state.json")
}

func loadState() (state, error) {
	var s state
	data, err := os.ReadFile(statePath())
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(data, &s)
}

func saveState(s state) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(statePath(), data, 0o644)
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Stdout = &out
	cmd.Stderr = &out
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
	err := cmd.Run()
	text := strings.TrimSpace(out.String())
	if err != nil {
		return text, fmt.Errorf("git %s: %w: %s", args[0], err, lastLines(text, 5))
	}
	return text, nil
}

func run(ctx context.Context, dir string, log io.Writer, args ...string) error {
	var tail bytes.Buffer
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Stdout = io.MultiWriter(log, &tail)
	cmd.Stderr = cmd.Stdout
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(tail.String(), 80))
	}
	return nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// FixModel is the agent that reviews releases and fixes failing tests. Set
// CRUSH_SELF_UPDATE_MODEL ("provider/model") to use another one.
const FixModel = "codex-cli/gpt-6.1-sol"

// Fix runs an AI agent in the checkout, headless, until it has staged a
// tested build (or given up): it reviews and merges the release when that is
// not merged yet, and otherwise resolves the clashes or failure. Its output
// is written to log.
func Fix(ctx context.Context, dir, tag string, clashes []string, failure string, log io.Writer) error {
	crush, err := installedBinary()
	if err != nil {
		return err
	}
	model := FixModel
	if custom := os.Getenv("CRUSH_SELF_UPDATE_MODEL"); custom != "" {
		model = custom
	}
	args := []string{crush, "run", "--quiet", "--cwd", dir, "--model", model}
	if model == FixModel {
		args = append(args, "--reasoning-effort", "high", "--fast")
	}
	prompt := FixPrompt(tag, clashes, failure)
	if !Merged(ctx, dir, tag) {
		if _, err := updateDir(); err != nil {
			return err
		}
		prompt = ReviewPrompt(tag, clashes, ReviewPath(tag))
	}
	args = append(args, prompt)
	if err := fixAgent(ctx, dir, log, args); err != nil {
		return fmt.Errorf("the agent stopped: %w", err)
	}
	if Staged(ctx, dir, tag) == "" {
		return errors.New("the agent finished without a passing build")
	}
	return nil
}

// LogPath is where the last update's build, test and agent output goes.
func LogPath() string {
	return filepath.Join(filepath.Dir(statePath()), "update.log")
}

// CreateLog starts a new update log, creating its folder when needed.
func CreateLog() (*os.File, error) {
	if _, err := updateDir(); err != nil {
		return nil, err
	}
	return os.Create(LogPath())
}
