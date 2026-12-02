// Package accounts keeps the folders of extra Claude Code and Codex
// sign-ins of the tools that take more than one (config.Account). Each
// account folder holds its own login; every other file and folder links to
// the tool's own folder (account 1), so an account has the same settings,
// skills, plugins, MCP tools and saved sessions, and a chat moved between
// accounts resumes with its full memory.
package accounts

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// own lists what each tool keeps per account: never linked.
var own = map[catwalk.Type][]string{
	config.TypeClaudeCode: {".credentials.json", ".claude.json", "daemon", "bridge-spawn", "statsig"},
	config.TypeCodexCLI:   {"auth.json", "app-server-control", "app-server-daemon", "ipc", "process_manager", ".sqlite-maintenance.lock"},
	config.TypeGrokCLI:    {"auth.json", "auth.json.lock", "active_sessions.json", "active_sessions.lock"},
}

// ownPrefixes are per-account lock files.
var ownPrefixes = []string{".oauth_refresh", ".lock"}

// neverLinked reports names never linked into an account. A tool folder
// kept in Git never lends its .git. Claude's folder lends no hidden (dot)
// name at all: its read-only sandbox guards many of them (.git, .agents,
// .aws, shell startup files…) and refuses to start when one is a symlink,
// so a read-only sub-agent on that account could not run (owner,
// 2026-10-24).
func neverLinked(kind catwalk.Type, name string) bool {
	return name == ".git" || (kind == config.TypeClaudeCode && strings.HasPrefix(name, "."))
}

// home is the tool's own folder, account 1's.
func home(kind catwalk.Type) (string, error) {
	switch kind {
	case config.TypeClaudeCode:
		if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
			return dir, nil
		}
		h, err := os.UserHomeDir()
		return filepath.Join(h, ".claude"), err
	case config.TypeCodexCLI:
		if dir := os.Getenv("CODEX_HOME"); dir != "" {
			return dir, nil
		}
		h, err := os.UserHomeDir()
		return filepath.Join(h, ".codex"), err
	case config.TypeGrokCLI:
		if dir := os.Getenv("GROK_HOME"); dir != "" {
			return dir, nil
		}
		h, err := os.UserHomeDir()
		return filepath.Join(h, ".grok"), err
	}
	return "", fmt.Errorf("%s has no accounts", kind)
}

var prepareMu sync.Mutex

// Prepare makes an account's folder, or brings it up to date: whatever the
// tool's own folder gained since is linked in, and Claude's MCP servers are
// copied into the account's own settings file. It returns the folder.
func Prepare(kind catwalk.Type, id string) (string, error) {
	prepareMu.Lock()
	defer prepareMu.Unlock()
	dir := config.AccountDir(id)
	if dir == "" {
		return "", errors.New("account 1 is the tool's own folder")
	}
	if kind == config.TypeAGYCLI {
		return dir, prepareAGY(dir)
	}
	src, err := home(kind)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(src)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	// A link made before that rule is taken away; the account's own files
	// (its login, a real folder) are left alone.
	if mine, err := os.ReadDir(dir); err == nil {
		for _, e := range mine {
			name := e.Name()
			if !neverLinked(kind, name) || e.Type()&os.ModeSymlink == 0 {
				continue
			}
			target := filepath.Join(dir, name)
			if link, err := os.Readlink(target); err == nil && link == filepath.Join(src, name) {
				if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
					return "", err
				}
			}
		}
	}
	for _, e := range entries {
		name := e.Name()
		if neverLinked(kind, name) || slices.Contains(own[kind], name) || slices.ContainsFunc(ownPrefixes, func(p string) bool { return strings.HasPrefix(name, p) }) {
			continue
		}
		target := filepath.Join(dir, name)
		if _, err := os.Lstat(target); err == nil {
			continue // linked before, or the account's own
		}
		if err := os.Symlink(filepath.Join(src, name), target); err != nil && !os.IsExist(err) {
			return "", err
		}
	}
	if kind == config.TypeClaudeCode {
		if err := syncClaudeSettings(dir); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// claudeSettingsFile is Claude Code's own settings file for an account,
// which also holds the login's account: ~/.claude.json for account 1 (in
// CLAUDE_CONFIG_DIR when that is set), the account folder's otherwise.
// Claude keeps that file in the account folder when it runs with
// CLAUDE_CONFIG_DIR.
func claudeSettingsFile(id string) (string, error) {
	if dir := config.AccountDir(id); dir != "" {
		return filepath.Join(dir, ".claude.json"), nil
	}
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return filepath.Join(d, ".claude.json"), nil
	}
	h, err := os.UserHomeDir()
	return filepath.Join(h, ".claude.json"), err
}

// syncClaudeSettings copies the MCP servers of account 1's Claude settings
// file into the account's.
func syncClaudeSettings(dir string) error {
	srcPath, err := claudeSettingsFile("")
	if err != nil {
		return err
	}
	src, err := os.ReadFile(srcPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	servers := gjson.GetBytes(src, "mcpServers")
	if !servers.Exists() {
		return nil
	}
	path := filepath.Join(dir, ".claude.json")
	cur, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(bytes.TrimSpace(cur)) == 0 {
		cur = []byte("{}")
	}
	if !json.Valid(cur) {
		return nil // Claude is mid-write; the next turn syncs it
	}
	if gjson.GetBytes(cur, "mcpServers").Raw == servers.Raw {
		return nil
	}
	next, err := sjson.SetRawBytes(cur, "mcpServers", []byte(servers.Raw))
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".claude.json.crush-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(next); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// LoginArgv is the command that signs an account in, in a terminal.
func LoginArgv(kind catwalk.Type, id string) ([]string, error) {
	if kind == config.TypeAGYCLI && id != "" {
		// AGY signs in when started with no arguments (1.5.13: `agy models`
		// only says to sign in first).
		bin, args, err := AGYCommand(id, AGYBin(), nil, true)
		return append([]string{bin}, args...), err
	}
	env := config.AccountEnv(kind, id)
	if len(env) == 0 {
		return nil, errors.New("account 1 signs in with the tool itself")
	}
	argv := append([]string{"env"}, env...)
	switch kind {
	case config.TypeClaudeCode:
		return append(argv, "claude", "auth", "login"), nil
	case config.TypeCodexCLI:
		return append(argv, "codex", "login"), nil
	case config.TypeGrokCLI:
		return append(argv, "grok", "login"), nil
	}
	return nil, fmt.Errorf("%s has no accounts", kind)
}

// Email is the email an account signed in with, read from the tool's own
// files, or "" while it has none or they can't be read: Claude Code keeps it
// in its settings file (oauthAccount.emailAddress), Codex in the ID token
// of auth.json (the token's email claim).
func Email(kind catwalk.Type, id string) string {
	switch kind {
	case config.TypeAGYCLI:
		if id != "" {
			return ""
		}
		h, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		data, err := os.ReadFile(filepath.Join(h, ".gemini", "google_accounts.json"))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(gjson.GetBytes(data, "active").String())
	case config.TypeClaudeCode:
		path, err := claudeSettingsFile(id)
		if err != nil {
			return ""
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(gjson.GetBytes(data, "oauthAccount.emailAddress").String())
	case config.TypeCodexCLI:
		dir := config.AccountDir(id)
		if dir == "" {
			var err error
			if dir, err = home(kind); err != nil {
				return ""
			}
		}
		data, err := os.ReadFile(filepath.Join(dir, "auth.json"))
		if err != nil {
			return ""
		}
		parts := strings.Split(gjson.GetBytes(data, "tokens.id_token").String(), ".")
		if len(parts) != 3 {
			return ""
		}
		claims, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(gjson.GetBytes(claims, "email").String())
	}
	return ""
}

// LoginEmail is Email, and for Grok the email in its auth.json, under its
// login's key. It is for hover text (the panel's usage list; owner,
// 2026-10-25); a Grok account's shown name stays its number.
func LoginEmail(kind catwalk.Type, id string) string {
	if kind != config.TypeGrokCLI {
		return Email(kind, id)
	}
	dir := config.AccountDir(id)
	if dir == "" {
		var err error
		if dir, err = home(kind); err != nil {
			return ""
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "auth.json"))
	if err != nil {
		return ""
	}
	email := ""
	gjson.ParseBytes(data).ForEach(func(_, login gjson.Result) bool {
		email = strings.TrimSpace(login.Get("email").String())
		return email == ""
	})
	return email
}

// Name is an account's shown name: the name it was given, else the email
// it signed in with, else its tool and number ("Claude 2").
func Name(cfg *config.Config, kind catwalk.Type, id string) string {
	if name := cfg.AccountGivenName(kind, id); name != "" {
		return name
	}
	if email := Email(kind, id); email != "" {
		return email
	}
	return cfg.AccountNumberName(kind, id)
}

// Shown is one account as it is named.
type Shown struct {
	Kind catwalk.Type
	ID   string // "" for the tool's own login
	Name string
	// Label is Name where accounts of both tools are named together (the
	// fallback order, a chat's notes when it switches accounts): another
	// account with the same name adds the tool, "you@gmail.com (Codex)", or
	// the tool and number when that account is the same tool's (owner,
	// 2026-10-21).
	Label string
}

// Every lists each tool's own login, then its added accounts, named.
func Every(cfg *config.Config) []Shown {
	var all []Shown
	for _, kind := range config.AccountKinds {
		mine := []Shown{{Kind: kind, Name: Name(cfg, kind, "")}}
		for _, a := range cfg.Accounts(kind) {
			mine = append(mine, Shown{Kind: kind, ID: a.ID, Name: Name(cfg, kind, a.ID)})
		}
		all = append(all, inOrder(cfg, kind, mine)...)
	}
	for i, me := range all {
		clash, sameTool := false, false
		for j, other := range all {
			if j != i && strings.EqualFold(other.Name, me.Name) {
				clash = true
				sameTool = sameTool || other.Kind == me.Kind
			}
		}
		switch {
		case sameTool:
			all[i].Label = fmt.Sprintf("%s (%s)", me.Name, cfg.AccountNumberName(me.Kind, me.ID))
		case clash:
			all[i].Label = fmt.Sprintf("%s (%s)", me.Name, config.AccountKindName(me.Kind))
		default:
			all[i].Label = me.Name
		}
	}
	return all
}

// OrderedIDs lists one tool's accounts in Settings order, including its own
// login, without reading names or credentials.
func OrderedIDs(cfg *config.Config, kind catwalk.Type) []string {
	list := []Shown{{Kind: kind}}
	for _, a := range cfg.Accounts(kind) {
		list = append(list, Shown{Kind: kind, ID: a.ID})
	}
	ids := make([]string, len(list))
	for i, a := range inOrder(cfg, kind, list) {
		ids[i] = a.ID
	}
	return ids
}

// inOrder puts one tool's accounts in the order the user set in Settings
// (options.account_order); accounts the order does not name keep their
// usual place after the named ones.
func inOrder(cfg *config.Config, kind catwalk.Type, list []Shown) []Shown {
	if cfg.Options == nil {
		return list
	}
	order := cfg.Options.AccountOrder[string(kind)]
	if len(order) == 0 {
		return list
	}
	rank := func(s Shown) int {
		if i := slices.Index(order, s.ID); i >= 0 {
			return i
		}
		return len(order)
	}
	slices.SortStableFunc(list, func(a, b Shown) int { return rank(a) - rank(b) })
	return list
}

// Label is an account's label (Shown.Label).
func Label(cfg *config.Config, kind catwalk.Type, id string) string {
	for _, s := range Every(cfg) {
		if s.Kind == kind && s.ID == id {
			return s.Label
		}
	}
	return Name(cfg, kind, id)
}

// SignedInFor lists one tool's signed-in accounts in Settings order, with
// labels disambiguated only against other accounts of the same tool.
func SignedInFor(cfg *config.Config, kind catwalk.Type) []Shown {
	if !config.HasAccounts(kind) {
		return nil
	}
	var out []Shown
	for _, s := range Every(cfg) {
		if s.Kind == kind && SignedIn(s.Kind, s.ID) {
			out = append(out, s)
		}
	}
	for i, me := range out {
		clash := false
		for j, other := range out {
			if j != i && strings.EqualFold(other.Name, me.Name) {
				clash = true
				break
			}
		}
		if clash {
			out[i].Label = fmt.Sprintf("%s (%s)", me.Name, cfg.AccountNumberName(me.Kind, me.ID))
		} else {
			out[i].Label = me.Name
		}
	}
	return out
}

// Resolve finds the account ID want names for kind: an account ID, email or
// shown name (any case), or "default" (also "1" or "own") for the tool's own
// login. An account that is not signed in, or a provider without accounts, is
// refused with the choices.
func Resolve(cfg *config.Config, kind catwalk.Type, providerLabel, want string) (string, error) {
	want = strings.TrimSpace(want)
	if !config.HasAccounts(kind) {
		return "", fmt.Errorf("%s has no accounts to choose from", providerLabel)
	}
	var choices []string
	for _, s := range Every(cfg) {
		if s.Kind != kind {
			continue
		}
		id := cmp.Or(s.ID, "default")
		choices = append(choices, fmt.Sprintf("%s (%s)", id, s.Name))
		match := strings.EqualFold(want, id) ||
			strings.EqualFold(want, s.Name) ||
			strings.EqualFold(want, s.Label) ||
			strings.EqualFold(want, cfg.AccountNumberName(s.Kind, s.ID)) ||
			(s.ID == "" && (want == "1" || strings.EqualFold(want, "own")))
		if !match {
			continue
		}
		if !SignedIn(s.Kind, s.ID) {
			return "", fmt.Errorf("the account %s is not signed in; sign it in from Crush's settings first", id)
		}
		return s.ID, nil
	}
	return "", fmt.Errorf("no %s account called %q; choose one of: %s", providerLabel, want, strings.Join(choices, ", "))
}

// SignedIn reports whether an account holds a login.
func SignedIn(kind catwalk.Type, id string) bool {
	if kind == config.TypeAGYCLI {
		return agySignedIn(id)
	}
	dir := config.AccountDir(id)
	if dir == "" {
		var err error
		if dir, err = home(kind); err != nil {
			return false
		}
	}
	name := ".credentials.json"
	if kind == config.TypeCodexCLI || kind == config.TypeGrokCLI {
		name = "auth.json"
	}
	if info, err := os.Stat(filepath.Join(dir, name)); err == nil && info.Size() > 0 {
		return true
	}
	if kind == config.TypeClaudeCode && Email(kind, id) != "" {
		return true
	}
	return false
}

// SignOutOwn revokes the tool's own (account 1) sign-in on this machine.
func SignOutOwn(ctx context.Context, kind catwalk.Type) error {
	switch kind {
	case config.TypeClaudeCode:
		runBestEffortLogout(ctx, "claude", "auth", "logout")
		if dir, err := home(kind); err == nil {
			_ = os.Remove(filepath.Join(dir, ".credentials.json"))
		}
		if path, err := claudeSettingsFile(""); err == nil {
			if err := deleteJSONField(path, "oauthAccount"); err != nil {
				return err
			}
		}
		return nil
	case config.TypeCodexCLI:
		runBestEffortLogout(ctx, "codex", "logout")
		dir, err := home(kind)
		if err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(dir, "auth.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	case config.TypeGrokCLI:
		runBestEffortLogout(ctx, "grok", "logout")
		dir, err := home(kind)
		if err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(dir, "auth.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	case config.TypeAGYCLI:
		if err := removeAGYLogin(""); err != nil {
			return err
		}
		if h, err := os.UserHomeDir(); err == nil {
			_ = deleteJSONField(filepath.Join(h, ".gemini", "google_accounts.json"), "active")
		}
		return nil
	}
	return fmt.Errorf("%s has no own sign-in to remove", kind)
}

func runBestEffortLogout(ctx context.Context, name string, args ...string) {
	if testing.Testing() {
		return
	}
	runCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	_ = exec.CommandContext(runCtx, name, args...).Run()
}

func deleteJSONField(path, key string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	next, err := sjson.DeleteBytes(data, key)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".crush-signout-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(next); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// NewID is a fresh account ID for kind, like "claude-2".
func NewID(kind catwalk.Type, taken []config.Account) string {
	base := strings.ToLower(config.AccountKindName(kind))
	for n := 2; ; n++ {
		id := fmt.Sprintf("%s-%d", base, n)
		if !slices.ContainsFunc(taken, func(a config.Account) bool { return a.ID == id }) {
			if _, err := os.Lstat(config.AccountDir(id)); os.IsNotExist(err) {
				return id
			}
		}
	}
}

// Remove deletes an account's folder: its login and the links in it. The
// linked files themselves belong to account 1 and stay.
func Remove(id string) error {
	dir := config.AccountDir(id)
	if dir == "" || filepath.Dir(dir) != config.AccountsDir() {
		return errors.New("not an account folder")
	}
	if err := removeAGYLogin(dir); err != nil {
		return err
	}
	return os.RemoveAll(dir) // RemoveAll removes links, never what they point at
}
