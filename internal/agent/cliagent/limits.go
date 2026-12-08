package cliagent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/accounts"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/google/uuid"
)

// Limit is one usage window of a CLI's subscription.
type Limit struct {
	Name     string    // "5h", "Weekly", or a model name
	Used     float64   // percent of the window used, 0-100
	ResetsAt time.Time // zero when unknown
	Model    string    // set when the limit applies to one model only
}

// Left is the percent of the window still available now.
func (l Limit) Left() float64 {
	if !l.ResetsAt.IsZero() && time.Now().After(l.ResetsAt) {
		return 100
	}
	return max(0, 100-l.Used)
}

// Limits are refreshed between turns at most this often; turns report
// their own updates as they happen.
const limitRefresh = 3 * time.Minute

var (
	// ErrAGYSignedOut means the keyring confirmed this AGY login is missing.
	ErrAGYSignedOut = errors.New("AGY account is signed out")

	// ErrAGYNoLimits means AGY's /usage report succeeded with no quota windows
	// (for example, a paid-credits / pay-as-you-go AGY account).
	ErrAGYNoLimits = errors.New("agy usage: no limits in the answer")

	// ErrNoUsageSource is a refresh's error for a CLI that reports no usage.
	ErrNoUsageSource = errors.New("This CLI does not report usage limits") //nolint:staticcheck
	// errRefreshPending is a forced refresh's error while another runs.
	errRefreshPending = errors.New("Usage refresh is already in progress") //nolint:staticcheck
)

// limitKey is one account of one CLI: account "" is the tool's own login,
// any other an options.accounts ID.
type limitKey struct {
	kind    catwalk.Type
	account string
}

type refillBalance struct {
	count     int
	expiresAt time.Time
}

// ponytail: in-process store, so the TUI only sees it in the default
// (non client/server) mode. The engine reads it through Snapshot and
// SetLimitsHook (engine-design.md 5.9 e).
var limitStore struct {
	sync.Mutex
	byKind  map[limitKey][]Limit
	fetched map[limitKey]time.Time
	pending map[limitKey]bool
	// readAt is when the last reading arrived. Unlike fetched, which a
	// failed refresh sets too as a backoff, it proves a reading exists.
	readAt map[limitKey]time.Time
	// lastErr is the last failed refresh since the last reading.
	lastErr map[limitKey]string
	// refills holds each Codex account's free refill count and next expiry.
	refills map[limitKey]refillBalance
	credits map[limitKey]*codexCredits
	// asked is when an account's usage was last asked for (refreshLimits),
	// which a turn's own update never is.
	asked map[limitKey]time.Time
	// seeded marks a reading that is only remembered from minutes ago or
	// an earlier run (adoptSavedLimits): it stands in until any real one
	// arrives, another engine's included.
	seeded map[limitKey]bool
	// modelsAt is when the per-model limits were read (a usage read; a
	// turn's own update copies the old ones).
	modelsAt map[limitKey]time.Time
	// hook is told about every new reading and every failed refresh.
	hook func(kind catwalk.Type, account string)
	// subs holds active subscriptions notified alongside hook after each
	// new reading and each failed refresh.
	nextSub uint64
	subs    map[uint64]func(kind catwalk.Type, account string)
	// replaced is set while a test's fetchers stand in for the real ones.
	replaced bool
}

// KindLimits is what the store knows about one account's usage limits.
type KindLimits struct {
	Kind             catwalk.Type
	Account          string // "" for the tool's own login
	Limits           []Limit
	Refills          int // free refills left (Codex); 0 when none or unread
	RefillExpiresAt  time.Time
	CreditBalance    string
	UnlimitedCredits bool
	ReadAt           time.Time // set only by setLimits
	Err              string    // last refresh error since the last reading
	Pending          bool
}

// Snapshot returns the store's state for every CLI with a usage fetcher
// (its own login) and every other account the store has heard of, sorted
// by kind, then account.
func Snapshot() []KindLimits {
	limitStore.Lock()
	defer limitStore.Unlock()
	keys := map[limitKey]bool{}
	for kind := range limitFetchers {
		keys[limitKey{kind: kind}] = true
		for _, m := range []map[limitKey]time.Time{limitStore.fetched, limitStore.readAt} {
			for k := range m {
				if k.kind == kind {
					keys[k] = true
				}
			}
		}
		for k := range limitStore.pending {
			if k.kind == kind {
				keys[k] = true
			}
		}
	}
	sorted := slices.SortedFunc(maps.Keys(keys), func(a, b limitKey) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.account, b.account))
	})
	out := make([]KindLimits, 0, len(sorted))
	for _, k := range sorted {
		refills := limitStore.refills[k]
		reading := KindLimits{
			Kind:            k.kind,
			Account:         k.account,
			Limits:          slices.Clone(limitStore.byKind[k]),
			Refills:         refills.count,
			RefillExpiresAt: refills.expiresAt,
			ReadAt:          limitStore.readAt[k],
			Err:             limitStore.lastErr[k],
			Pending:         limitStore.pending[k],
		}
		if credits := limitStore.credits[k]; credits != nil {
			reading.CreditBalance, reading.UnlimitedCredits = credits.Balance, credits.Unlimited
		}
		out = append(out, reading)
	}
	return out
}

// SetLimitsHook installs fn, called after each new reading and each failed
// refresh, with no lock held. nil uninstalls it.
func SetLimitsHook(fn func(kind catwalk.Type, account string)) {
	limitStore.Lock()
	defer limitStore.Unlock()
	limitStore.hook = fn
}

// SubscribeLimits registers fn to be called after each new reading and each
// failed refresh, with no lock held. The returned function removes the
// subscription and is safe to call more than once.
func SubscribeLimits(fn func(kind catwalk.Type, account string)) func() {
	if fn == nil {
		return func() {}
	}
	limitStore.Lock()
	limitStore.nextSub++
	id := limitStore.nextSub
	if limitStore.subs == nil {
		limitStore.subs = map[uint64]func(kind catwalk.Type, account string){}
	}
	limitStore.subs[id] = fn
	limitStore.Unlock()
	return func() {
		limitStore.Lock()
		delete(limitStore.subs, id)
		limitStore.Unlock()
	}
}

// limitsChanged tells the hook and any active subscribers that an account
// changed. Callers hold no store lock.
func limitsChanged(k limitKey) {
	limitStore.Lock()
	fn := limitStore.hook
	var subs []func(kind catwalk.Type, account string)
	if len(limitStore.subs) > 0 {
		subs = make([]func(kind catwalk.Type, account string), 0, len(limitStore.subs))
		for _, sub := range limitStore.subs {
			subs = append(subs, sub)
		}
	}
	limitStore.Unlock()
	if fn != nil {
		fn(k.kind, k.account)
	}
	for _, sub := range subs {
		sub(k.kind, k.account)
	}
}

// forgetKind drops everything the store knows about kind's accounts.
// Callers hold the store lock.
func forgetKind(kind catwalk.Type) {
	of := func(k limitKey) bool { return k.kind == kind }
	maps.DeleteFunc(limitStore.byKind, func(k limitKey, _ []Limit) bool { return of(k) })
	maps.DeleteFunc(limitStore.fetched, func(k limitKey, _ time.Time) bool { return of(k) })
	maps.DeleteFunc(limitStore.readAt, func(k limitKey, _ time.Time) bool { return of(k) })
	maps.DeleteFunc(limitStore.lastErr, func(k limitKey, _ string) bool { return of(k) })
	maps.DeleteFunc(limitStore.refills, func(k limitKey, _ refillBalance) bool { return of(k) })
	maps.DeleteFunc(limitStore.credits, func(k limitKey, _ *codexCredits) bool { return of(k) })
	maps.DeleteFunc(limitStore.asked, func(k limitKey, _ time.Time) bool { return of(k) })
	maps.DeleteFunc(limitStore.seeded, func(k limitKey, _ bool) bool { return of(k) })
	maps.DeleteFunc(limitStore.modelsAt, func(k limitKey, _ time.Time) bool { return of(k) })
}

// ForgetAccountLimits drops remembered and cached usage readings for one
// account (in memory and on disk) after signing out or removing its key.
func ForgetAccountLimits(kind catwalk.Type, account string) {
	k := limitKey{kind: kind, account: account}
	limitStore.Lock()
	delete(limitStore.byKind, k)
	delete(limitStore.fetched, k)
	delete(limitStore.readAt, k)
	delete(limitStore.lastErr, k)
	delete(limitStore.refills, k)
	delete(limitStore.credits, k)
	delete(limitStore.asked, k)
	delete(limitStore.seeded, k)
	delete(limitStore.modelsAt, k)
	limitStore.Unlock()
	if path := sharedLimitsPath(k); path != "" {
		_ = os.Remove(path)
	}
	if path := savedLimitsPath(k); path != "" {
		_ = os.Remove(path)
	}
	limitsChanged(k)
}

// limitCredential reports whether k currently has a stored login or API
// key on this machine, so signed-out tools do not reload stale saved limits.
func limitCredential(ctx context.Context, k limitKey) (bool, error) {
	switch k.kind {
	case config.TypeAGYCLI:
		return accounts.AGYLoginStatus(ctx, k.account)
	case config.TypeClaudeCode, config.TypeCodexCLI, config.TypeGrokCLI:
		return accounts.SignedIn(k.kind, k.account), nil
	case config.TypeOpenCodeCLI, config.TypeCommandCodeCLI:
		return SignedIn(k.kind), nil
	default:
		return true, nil
	}
}

// SetLimitFetchersForTest makes fetchers the only usage fetchers, with an
// empty store for them, until restore runs. Tests use it so that no real
// CLI or account is asked. A fetcher reads the account it is asked about
// with LimitAccount.
func SetLimitFetchersForTest(fetchers map[catwalk.Type]func(context.Context) ([]Limit, error)) (restore func()) {
	limitStore.Lock()
	defer limitStore.Unlock()
	saved := limitFetchers
	limitFetchers = maps.Clone(fetchers)
	limitStore.replaced = true
	for kind := range fetchers {
		forgetKind(kind)
	}
	return func() {
		limitStore.Lock()
		defer limitStore.Unlock()
		limitFetchers = saved
		limitStore.replaced = false
		for kind := range fetchers {
			forgetKind(kind)
		}
	}
}

// LimitFetchersReplaced reports whether a test's fetchers stand in for the
// real ones (SetLimitFetchersForTest).
func LimitFetchersReplaced() bool {
	limitStore.Lock()
	defer limitStore.Unlock()
	return limitStore.replaced
}

// Limits returns the last known usage limits of a CLI's own login that
// apply to a model, or nil.
func Limits(kind catwalk.Type, model string) []Limit {
	return AccountLimits(kind, "", model)
}

// AccountLimits returns the last known usage limits of one account that
// apply to a model, or nil.
func AccountLimits(kind catwalk.Type, account, model string) []Limit {
	limitStore.Lock()
	defer limitStore.Unlock()
	stored := limitStore.byKind[limitKey{kind, account}]
	named := usageModel(stored, model)
	var limits []Limit
	for _, l := range stored {
		if l.Model == "" || l.Model == named {
			limits = append(limits, l)
		}
	}
	return limits
}

// effortWords are the effort levels a CLI's model name may end in.
var effortWords = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// usageModel is the per-model name model's usage is stored under: its own,
// else its name without the effort word, else that name's effort-tiered
// entry (gemini-3.8-flash-high read gemini-3.8-flash-tiered; owner,
// 2026-10-22), else the model family it belongs to. "" when none is stored.
func usageModel(limits []Limit, model string) string {
	has := func(name string) bool {
		return name != "" && slices.ContainsFunc(limits, func(l Limit) bool { return l.Model == name })
	}
	if has(model) {
		return model
	}
	for _, word := range effortWords {
		base, ok := strings.CutSuffix(model, "-"+word)
		if !ok {
			continue
		}
		for _, name := range []string{base, base + "-tiered"} {
			if has(name) {
				return name
			}
		}
	}
	// A limit named after a model family ("Fable", "Gemini 4 Argon")
	// applies to the models whose name has all its words; the family with
	// the most words wins (Argon's own limit over Gemini's).
	words := nameWords(model)
	best, most := "", 0
	for _, l := range limits {
		family := nameWords(l.Model)
		if len(family) > most && !slices.ContainsFunc(family, func(w string) bool { return !slices.Contains(words, w) }) {
			best, most = l.Model, len(family)
		}
	}
	return best
}

// dashedVersion is a version written with a dash in a model id: the 5-5 of
// claude-opus-5-5-high, which its usage limit names 5.5 ("Claude Opus 5.5").
// Only short numbers on both sides, so a date (4-20250514) stays apart.
var dashedVersion = regexp.MustCompile(`(^|[^\pL\pN.])(\d{1,2})-(\d{1,2})($|[^\pL\pN.])`)

// nameWords are a model name's words in lower case: "gemini-4-argon-high"
// and "Gemini 4 Argon" share gemini, 4 and argon. A version stays whole
// (3.8 is no 3), and one written with a dash is the same version (5-5 is
// 5.5).
func nameWords(name string) []string {
	var words []string
	name = dashedVersion.ReplaceAllString(name, "${1}${2}.${3}${4}")
	for _, word := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return r != '.' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if word = strings.Trim(word, "."); word != "" {
			words = append(words, word)
		}
	}
	return words
}

// LimitNamesModel reports whether a usage-limit message is about model
// alone, not the whole account: it names the model, or the family the
// account counts that model's usage under ("You've hit your Fable limit").
func LimitNamesModel(kind catwalk.Type, account, model, text string) bool {
	if model == "" {
		return false
	}
	limitStore.Lock()
	family := usageModel(limitStore.byKind[limitKey{kind, account}], model)
	limitStore.Unlock()
	base := model
	for _, word := range effortWords {
		if cut, ok := strings.CutSuffix(model, "-"+word); ok {
			base = cut
			break
		}
	}
	said := nameWords(text)
	for _, name := range []string{family, base} {
		words := nameWords(name)
		if len(words) > 0 && !slices.ContainsFunc(words, func(w string) bool { return !slices.Contains(said, w) }) {
			return true
		}
	}
	return false
}

// SameLimitModel reports whether two models of an account run out
// together: the same model, or two whose usage the account counts under
// one family.
func SameLimitModel(kind catwalk.Type, account, a, b string) bool {
	if a == b {
		return true
	}
	limitStore.Lock()
	defer limitStore.Unlock()
	stored := limitStore.byKind[limitKey{kind, account}]
	family := usageModel(stored, a)
	return family != "" && family == usageModel(stored, b)
}

// Refills is how many free refills an account has left, as last read.
func Refills(kind catwalk.Type, account string) int {
	limitStore.Lock()
	defer limitStore.Unlock()
	return limitStore.refills[limitKey{kind, account}].count
}

// HasCredits reports whether the account has remaining or unlimited Codex
// credits, as last read.
func HasCredits(kind catwalk.Type, account string) bool {
	limitStore.Lock()
	credits := limitStore.credits[limitKey{kind, account}]
	limitStore.Unlock()
	if credits == nil {
		return false
	}
	if credits.Unlimited {
		return true
	}
	bal, err := strconv.ParseFloat(strings.TrimSpace(credits.Balance), 64)
	return err == nil && bal > 0
}

// StoreAccountCredits sets an account's cached Codex credit balance.
func StoreAccountCredits(kind catwalk.Type, account, balance string, unlimited bool) {
	limitStore.Lock()
	if limitStore.credits == nil {
		limitStore.credits = map[limitKey]*codexCredits{}
	}
	limitStore.credits[limitKey{kind, account}] = &codexCredits{Balance: balance, Unlimited: unlimited}
	limitStore.Unlock()
}

// StoreLimits puts limits read elsewhere (the shared engine's reading,
// engine-design.md 5.13) into the cache Limits reads. It reports whether
// anything was stored.
func StoreLimits(kind catwalk.Type, limits []Limit) bool {
	return StoreAccountLimits(kind, "", limits, -1)
}

// StoreAccountLimits is StoreLimits for any account, with its refill
// count (negative leaves the count as it is).
func StoreAccountLimits(kind catwalk.Type, account string, limits []Limit, refills int) bool {
	return StoreAccountLimitsAt(kind, account, limits, refills, time.Time{}, time.Now())
}

// StoreAccountLimitsAt copies the engine's reading with its original time
// and refill details so a client cannot save an old reading as new.
func StoreAccountLimitsAt(kind catwalk.Type, account string, limits []Limit, refills int, expiresAt, readAt time.Time) bool {
	if len(limits) == 0 {
		return false
	}
	if readAt.IsZero() {
		readAt = time.Now()
	}
	storeLimitsReading(limitKey{kind, account}, sharedLimits{
		Limits: limits, Refills: refills, RefillExpiresAt: expiresAt, ReadAt: readAt,
	})
	return true
}

// setLimits stores a reading; refills < 0 keeps the known refill count
// (a turn's own updates carry none).
func setLimits(k limitKey, limits []Limit, refills int) {
	setLimitsAt(k, limits, refills, time.Now())
}

// setLimitsAt is setLimits for a reading taken at a known time (another
// engine's, limits_shared.go).
func setLimitsAt(k limitKey, limits []Limit, refills int, at time.Time) {
	storeLimitsReading(k, sharedLimits{Limits: limits, Refills: refills, ReadAt: at})
}

func storeLimitsReading(k limitKey, reading sharedLimits) {
	if !reading.hasReading() {
		return
	}
	limitStore.Lock()
	if limitStore.byKind == nil {
		limitStore.byKind = map[limitKey][]Limit{}
	}
	if limitStore.fetched == nil {
		limitStore.fetched = map[limitKey]time.Time{}
	}
	if limitStore.readAt == nil {
		limitStore.readAt = map[limitKey]time.Time{}
	}
	if limitStore.refills == nil {
		limitStore.refills = map[limitKey]refillBalance{}
	}
	if len(reading.Limits) > 0 {
		limitStore.byKind[k] = reading.Limits
	}
	limitStore.fetched[k] = time.Now()
	limitStore.readAt[k] = reading.ReadAt
	if reading.Refills >= 0 {
		limitStore.refills[k] = refillBalance{count: reading.Refills, expiresAt: reading.RefillExpiresAt}
	}
	if reading.Credits != nil {
		if limitStore.credits == nil {
			limitStore.credits = map[limitKey]*codexCredits{}
		}
		limitStore.credits[k] = reading.Credits
	}
	delete(limitStore.lastErr, k)
	delete(limitStore.seeded, k)
	reading.ModelsAt = limitStore.modelsAt[k]
	limitStore.Unlock()
	// A turn without a refill balance must not overwrite another engine's
	// newer refill details with the count and expiry cached by this engine.
	saveLimitsReading(k, reading)
	limitsChanged(k)
}

// limitAccountKey carries the account a fetch is for.
type limitAccountKey struct{}

// limitReadingKey carries the account details a fetch reports with its windows.
type limitReadingKey struct{}

// LimitAccount is the account a usage fetch is for ("" for the tool's own
// login).
func LimitAccount(ctx context.Context) string {
	id, _ := ctx.Value(limitAccountKey{}).(string)
	return id
}

// ReportRefills tells the store how many free refills the account being
// fetched has. Fetchers that know call it.
func ReportRefills(ctx context.Context, n int) {
	if reading, ok := ctx.Value(limitReadingKey{}).(*sharedLimits); ok {
		reading.Refills = n
	}
}

// RefreshLimits asks a CLI's service for its own login's usage limits
// unless they are recent. It reports whether new limits were stored.
func RefreshLimits(ctx context.Context, kind catwalk.Type) bool {
	updated, _ := refreshLimits(ctx, limitKey{kind: kind}, false)
	return updated
}

// RefreshLimitsNow bypasses the refresh interval for an explicit usage request.
// Concurrent requests still share the same in-flight guard.
func RefreshLimitsNow(ctx context.Context, kind catwalk.Type) error {
	_, err := refreshLimits(ctx, limitKey{kind: kind}, true)
	return err
}

// RefreshAccountLimits refreshes one account's usage limits; force skips
// the refresh interval. It reports whether new limits were stored.
func RefreshAccountLimits(ctx context.Context, kind catwalk.Type, account string, force bool) (bool, error) {
	return refreshLimits(ctx, limitKey{kind, account}, force)
}

// RefreshLimitsDuringTurn starts a usage reading for a turn that is still
// working or has just ended, so its meter moves every tool step and shows
// the whole turn once it ends. Every call fetches fresh: a reading belongs
// to the moment it was asked for, so the idle refresh interval does not
// apply. A call while a read is on its way is not dropped (owner,
// 2026-11-15: an Agy meter lagged behind its tool calls): one more read
// follows that one, covering every call made meanwhile.
func RefreshLimitsDuringTurn(ctx context.Context, kind catwalk.Type, account string) {
	if realLimitsOffInTests() {
		return
	}
	k := limitKey{kind, account}
	turnReads.Lock()
	if turnReads.running[k] {
		turnReads.again[k] = true
		turnReads.Unlock()
		return
	}
	turnReads.running[k] = true
	turnReads.Unlock()
	// The turn's own usage: no other engine's reading has it.
	ctx = freshLimits(context.WithoutCancel(ctx))
	go func() {
		for {
			readTurnLimits(ctx, k)
			turnReads.Lock()
			if !turnReads.again[k] {
				delete(turnReads.running, k)
				turnReads.Unlock()
				return
			}
			delete(turnReads.again, k)
			turnReads.Unlock()
		}
	}()
}

func readTurnLimits(ctx context.Context, k limitKey) {
	read := func() error {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		return ReadAccountLimitsNow(ctx, k.kind, k.account)
	}
	var balance string
	if k.kind == config.TypeCodexCLI {
		balance = paidCodexBalance(k)
	}
	if err := read(); err != nil || balance == "" || paidCodexBalance(k) != balance {
		return
	}
	// A turn can finish before OpenAI posts its charge. Check once more
	// if the account has paid credits and the first read stayed the same.
	<-time.After(5 * time.Second)
	if paidCodexBalance(k) == balance {
		_ = read()
	}
}

// paidCodexBalance returns the last confirmed balance if it can be spent.
func paidCodexBalance(k limitKey) string {
	limitStore.Lock()
	credits := limitStore.credits[k]
	limitStore.Unlock()
	if credits == nil || credits.Unlimited {
		return ""
	}
	balance := strings.TrimSpace(credits.Balance)
	if amount, err := strconv.ParseFloat(balance, 64); err != nil || amount <= 0 {
		return ""
	}
	return balance
}

// turnReads lists the accounts with a turn's read on its way, and those
// asked again meanwhile.
var turnReads = struct {
	sync.Mutex
	running, again map[limitKey]bool
}{running: map[limitKey]bool{}, again: map[limitKey]bool{}}

// realLimitsOffInTests reports a test that left the real fetchers in
// place: its turns never ask a real tool's account (the engine's start
// does the same, backend.startLimits).
func realLimitsOffInTests() bool {
	return testing.Testing() && !LimitFetchersReplaced()
}

// refreshUsageDuringTurn asks for k's whole usage reading while a turn of
// it runs, at most every limitRefresh. A turn's own update carries the
// account's windows only: a model family's limit (Claude's weekly Fable
// one) comes from the usage address, which the apps' timers do not ask
// while a chat works (owner, 2026-11-12: the chat in use lacked its Fable
// limit). The reading is shared between engines like any other.
func refreshUsageDuringTurn(ctx context.Context, k limitKey) {
	limitStore.Lock()
	recent := time.Since(limitStore.asked[k]) < limitRefresh
	limitStore.Unlock()
	if recent || realLimitsOffInTests() || takeModelLimits(k) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	go func() { _, _ = refreshLimits(ctx, k, true) }()
}

// ReadAccountLimitsNow reads one account's usage limits fresh from the tool
// into the store (bypassing another engine's shared cache), waiting out a
// refresh already on its way rather than failing. If that in-flight refresh
// just landed a fresh reading, reuse it instead of starting a duplicate fetch.
// It returns the reading's error; ErrNoUsageSource for a CLI without one.
func ReadAccountLimitsNow(ctx context.Context, kind catwalk.Type, account string) error {
	k := limitKey{kind, account}
	started := time.Now()
	liveCtx := sharedFreshLimits(ctx)
	waited := false
	for {
		if waited {
			limitStore.Lock()
			pending := limitStore.pending[k]
			fresh := !pending && limitStore.lastErr[k] == "" && !limitStore.readAt[k].Before(started) &&
				(len(limitStore.byKind[k]) > 0 || limitStore.credits[k] != nil)
			limitStore.Unlock()
			if fresh {
				return nil
			}
		}
		_, err := refreshLimits(liveCtx, k, true)
		if !errors.Is(err, errRefreshPending) {
			return err
		}
		waited = true
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func refreshLimits(ctx context.Context, k limitKey, force bool) (bool, error) {
	if !LimitFetchersReplaced() {
		signedIn, err := limitCredential(ctx, k)
		if err != nil {
			return false, err
		}
		if !signedIn {
			ForgetAccountLimits(k.kind, k.account)
			if k.kind == config.TypeAGYCLI {
				return false, ErrAGYSignedOut
			}
			return false, nil
		}
	}
	// The newest amounts any engine saved show while the read is on its
	// way, and stay if it is refused; a fresh one makes the read not due.
	adoptSavedLimits(k)
	limitStore.Lock()
	fetch := limitFetchers[k.kind]
	if fetch == nil {
		limitStore.Unlock()
		return false, ErrNoUsageSource
	}
	if limitStore.pending[k] {
		limitStore.Unlock()
		return false, errRefreshPending
	}
	if !force && time.Since(limitStore.fetched[k]) < limitRefresh {
		limitStore.Unlock()
		return false, nil
	}
	if limitStore.pending == nil {
		limitStore.pending = map[limitKey]bool{}
	}
	limitStore.pending[k] = true
	if limitStore.asked == nil {
		limitStore.asked = map[limitKey]time.Time{}
	}
	limitStore.asked[k] = time.Now()
	limitStore.Unlock()
	defer func() {
		limitStore.Lock()
		delete(limitStore.pending, k)
		limitStore.Unlock()
	}()
	reading, err := readLimits(context.WithValue(ctx, limitAccountKey{}, k.account), k, fetch)
	if err == nil && force && !reading.hasReading() {
		err = errors.New("No usage windows were returned by this CLI")
	}
	if err != nil {
		// Back off like a success so a broken source isn't hammered.
		limitStore.Lock()
		if limitStore.fetched == nil {
			limitStore.fetched = map[limitKey]time.Time{}
		}
		if limitStore.lastErr == nil {
			limitStore.lastErr = map[limitKey]string{}
		}
		limitStore.fetched[k] = time.Now()
		limitStore.lastErr[k] = err.Error()
		limitStore.Unlock()
		slog.Debug("Usage read failed", "kind", k.kind, "account", k.account, "forced", force, "error", err)
		limitsChanged(k)
		return false, err
	}
	slog.Debug("Usage read", "kind", k.kind, "account", k.account, "forced", force, "read_at", reading.ReadAt)
	// A usage read holds the per-model limits as of its own time.
	limitStore.Lock()
	if limitStore.modelsAt == nil {
		limitStore.modelsAt = map[limitKey]time.Time{}
	}
	limitStore.modelsAt[k] = reading.ReadAt
	limitStore.Unlock()
	storeLimitsReading(k, reading)
	return true, nil
}

var limitFetchers = map[catwalk.Type]func(context.Context) ([]Limit, error){
	config.TypeClaudeCode:     fetchClaudeLimits,
	config.TypeCodexCLI:       fetchCodexLimits,
	config.TypeAGYCLI:         fetchAGYLimits,
	config.TypeGrokCLI:        fetchGrokLimits,
	config.TypeOpenCodeCLI:    fetchOpenCodeLimits,
	config.TypeCommandCodeCLI: fetchCommandCodeLimits,
}

// fetchGrokLimits asks `grok agent stdio` for the billing config behind
// Grok's /usage view, through its ACP extension method x.ai/billing
// (extension methods go on the wire with a leading underscore).
func fetchGrokLimits(ctx context.Context) ([]Limit, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	p, err := startProcEnv("", config.AccountEnv(config.TypeGrokCLI, LimitAccount(ctx)), "grok", "agent", "--no-leader", "stdio")
	if err != nil {
		return nil, err
	}
	defer func() {
		p.kill()
		p.finish() // Reap the short-lived usage probe as well as stopping it.
	}()
	defer p.watchCancel(ctx, p.closeInput)()
	_ = p.send(map[string]any{"jsonrpc": "2.0", "id": "1", "method": "initialize", "params": map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}})
	for p.lines.Scan() {
		var msg rpcMessage
		if json.Unmarshal(p.lines.Bytes(), &msg) != nil {
			continue
		}
		switch strings.Trim(string(msg.ID), `"`) {
		case "1":
			_ = p.send(map[string]any{"jsonrpc": "2.0", "id": "2", "method": "_x.ai/billing", "params": map[string]any{}})
		case "2":
			if msg.Error != nil {
				return nil, errors.New(msg.Error.Message)
			}
			return grokBilling(msg.Result)
		}
	}
	return nil, exitError("grok", p)
}

func grokBilling(raw json.RawMessage) ([]Limit, error) {
	var res struct {
		Config struct {
			Period struct {
				Type string    `json:"type"`
				End  time.Time `json:"end"`
			} `json:"currentPeriod"`
			// A plain number or {"val": n}, like Grok's other amounts;
			// absent until something is used.
			UsagePercent json.RawMessage `json:"creditUsagePercent"`
		} `json:"config"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	c := res.Config
	if c.Period.Type == "" {
		return nil, errors.New("grok reported no usage period")
	}
	var used float64
	if json.Unmarshal(c.UsagePercent, &used) != nil {
		var v struct{ Val float64 }
		_ = json.Unmarshal(c.UsagePercent, &v)
		used = v.Val
	}
	name := strings.ToLower(strings.TrimPrefix(c.Period.Type, "USAGE_PERIOD_TYPE_"))
	if name == "" {
		return nil, errors.New("grok reported an empty usage period")
	}
	name = strings.ToUpper(name[:1]) + name[1:]
	return []Limit{{Name: name, Used: used, ResetsAt: c.Period.End}}, nil
}

// agyUsageTimeout bounds one run of AGY's usage report.
var agyUsageTimeout = 15 * time.Second

// agyUsageMissing is set once this agy answered /usage with a model turn:
// an agy too old for the command would spend a request on every read.
var agyUsageMissing atomic.Bool

// fetchAGYLimits reads AGY's own usage report, `agy -p /usage`: every
// limit group with its five-hour and weekly parts, Gemini 4 Argon's own
// weekly limit among them (owner, 2026-11-12; the Cloud Code address read
// before lists neither Argon nor the weekly parts). The report costs no
// model request and, with its log sent nowhere, leaves no file behind. AGY
// renews its own login as it runs.
func fetchAGYLimits(ctx context.Context) ([]Limit, error) {
	if agyUsageMissing.Load() {
		return nil, errors.New("this agy has no usage report; update it")
	}
	ctx, cancel := context.WithTimeout(ctx, agyUsageTimeout)
	defer cancel()
	name, args, err := accounts.AGYCommand(LimitAccount(ctx), agyBin(),
		[]string{"-p", "/usage", "--output-format", "json", "--log-file", os.DevNull}, false)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = os.TempDir()
	ownGroup(cmd)
	cmd.Cancel = func() error {
		(&proc{cmd: cmd}).kill()
		return nil
	}
	cmd.WaitDelay = time.Second // A helper may inherit stdout past cancellation.
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("agy usage: %w", err)
	}
	limits, turns, err := agyUsage(out)
	if turns > 0 {
		agyUsageMissing.Store(true)
	}
	return limits, err
}

// agyWindows names a usage part's window as the other tools' are named.
var agyWindows = map[string]string{"5h": "5h", "weekly": "Weekly"}

// agyBucket is one window of a usage group in AGY's usage report.
type agyBucket struct {
	Window    string   `json:"window"`
	Remaining *float64 `json:"remaining_fraction"`
	ResetTime string   `json:"reset_time"`
}

// agyUsage reads the usage report's answer into limits, each tied to the
// model families of its group, and the model turns the answer took (none,
// unless agy took /usage for a prompt).
func agyUsage(out []byte) (limits []Limit, turns int, err error) {
	var res struct {
		Status  string `json:"status"`
		Turns   int    `json:"num_turns"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Groups []struct {
					Name        string      `json:"name"`
					Description string      `json:"description"`
					Buckets     []agyBucket `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, 0, fmt.Errorf("agy usage: %w", err)
	}
	hasBuckets := false
	for _, g := range res.Command.Data.Groups {
		if len(g.Buckets) > 0 {
			hasBuckets = true
		}
		families := agyFamilies(g.Name, g.Description)
		// The five-hour part always comes before the weekly one (owner,
		// 2026-11-20); AGY may report them either way round.
		slices.SortStableFunc(g.Buckets, func(a, b agyBucket) int {
			weekly := func(w string) int {
				if w == "weekly" {
					return 1
				}
				return 0
			}
			return cmp.Compare(weekly(a.Window), weekly(b.Window))
		})
		for _, b := range g.Buckets {
			if b.Remaining == nil {
				continue
			}
			reset, _ := time.Parse(time.RFC3339, b.ResetTime)
			for _, family := range families {
				limits = append(limits, Limit{Name: cmp.Or(agyWindows[b.Window], b.Window, "Limit"), Used: (1 - *b.Remaining) * 100, ResetsAt: reset, Model: family})
			}
		}
	}
	if len(limits) == 0 {
		if !hasBuckets && res.Turns == 0 && res.Command.Name == "usage" && (res.Status == "" || strings.EqualFold(res.Status, "SUCCESS")) {
			return nil, 0, ErrAGYNoLimits
		}
		return nil, res.Turns, errors.New("agy usage: no usage report in the answer")
	}
	return limits, res.Turns, nil
}

// agyFamilies names the model families a usage group covers, for
// usageModel to match a chat's model against. A group lists its families
// ("Models within this group: Gemini Flash, Gemini Pro"); one that lists
// none is its own name ("Gemini 4 Argon"). Families that share words stand
// for every model with those words ("Gemini": the general Gemini limit,
// which Gemini 4 Hydrogen counts against too; owner, 2026-11-12), and the
// rest are named one by one (Claude Opus, Claude Sonnet, GPT-OSS).
func agyFamilies(name, description string) []string {
	_, list, _ := strings.Cut(description, "Models within this group:")
	var families []string
	for family := range strings.SplitSeq(list, ",") {
		if family = strings.Trim(family, " ."); family != "" {
			families = append(families, family)
		}
	}
	if len(families) == 0 {
		return []string{name}
	}
	var shared []string
	for _, word := range nameWords(families[0]) {
		if !slices.ContainsFunc(families[1:], func(f string) bool { return !slices.Contains(nameWords(f), word) }) {
			shared = append(shared, word)
		}
	}
	if len(families) > 1 && len(shared) > 0 {
		return []string{strings.Join(shared, " ")}
	}
	return families
}

// windowName names a usage window by its length.
func windowName(minutes int) string {
	switch {
	case minutes == 7*24*60:
		return "Weekly"
	case minutes == 30*24*60:
		return "Monthly"
	case minutes >= 24*60 && minutes%(24*60) == 0:
		return fmt.Sprintf("%dd", minutes/(24*60))
	case minutes >= 60 && minutes%60 == 0:
		return fmt.Sprintf("%dh", minutes/60)
	case minutes > 0:
		return fmt.Sprintf("%dm", minutes)
	}
	return "Limit"
}

// Claude windows by the key Anthropic reports them under.
var claudeWindows = []struct{ key, name string }{
	{"five_hour", "5h"},
	{"seven_day", "Weekly"},
	{"seven_day_opus", "Weekly Opus"},
	{"seven_day_sonnet", "Weekly Sonnet"},
}

// claudeRateLimit reads the rate_limit_event Claude Code emits each turn.
// Its utilization is a fraction; resetsAt is Unix seconds. Newer Claude Code
// releases may omit unifiedWindows and report a single window at the top
// level via rateLimitType, utilization, and resetsAt.
func claudeRateLimit(raw json.RawMessage) []Limit {
	var ev struct {
		Info struct {
			RateLimitType string   `json:"rateLimitType"`
			Utilization   *float64 `json:"utilization"`
			ResetsAt      int64    `json:"resetsAt"`
			Windows       map[string]*struct {
				Utilization float64 `json:"utilization"`
				ResetsAt    int64   `json:"resetsAt"`
			} `json:"unifiedWindows"`
		} `json:"rate_limit_info"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return nil
	}
	var limits []Limit
	for _, w := range claudeWindows {
		if v := ev.Info.Windows[w.key]; v != nil {
			limits = append(limits, Limit{Name: w.name, Used: v.Utilization * 100, ResetsAt: unixTime(v.ResetsAt)})
		}
	}
	if ev.Info.RateLimitType != "" && ev.Info.Utilization != nil {
		for _, w := range claudeWindows {
			if w.key != ev.Info.RateLimitType {
				continue
			}
			if !slices.ContainsFunc(limits, func(l Limit) bool { return l.Name == w.name }) {
				limits = append(limits, Limit{Name: w.name, Used: *ev.Info.Utilization * 100, ResetsAt: unixTime(ev.Info.ResetsAt)})
			}
			break
		}
	}
	return limits
}

// claudeUsageURL is Anthropic's usage endpoint (the one behind Claude
// Code's /usage). Tests point it at a local server.
var claudeUsageURL = "https://api.anthropic.com/api/oauth/usage"

// claudeCredentials is the OAuth part of Claude Code's credentials file.
type claudeCredentials struct {
	OAuth struct {
		AccessToken           string   `json:"accessToken"`
		RefreshToken          string   `json:"refreshToken"`
		ExpiresAt             int64    `json:"expiresAt"`
		RefreshTokenExpiresAt int64    `json:"refreshTokenExpiresAt"`
		Scopes                []string `json:"scopes"`
	} `json:"claudeAiOauth"`
}

func readClaudeCredentials(dir string) (claudeCredentials, error) {
	var creds claudeCredentials
	data, err := os.ReadFile(filepath.Join(dir, ".credentials.json"))
	if err != nil {
		return creds, err
	}
	err = json.Unmarshal(data, &creds)
	return creds, err
}

// claudeLoginExpired reports whether the login needs renewing; a token
// about to expire counts as expired.
func claudeLoginExpired(creds claudeCredentials) bool {
	return creds.OAuth.AccessToken == "" || time.Now().Add(time.Minute).After(time.UnixMilli(creds.OAuth.ExpiresAt))
}

// refreshClaudeLogin has Claude Code renew the account's login. Its status
// command refreshes the OAuth token, without a browser or a model request.
func refreshClaudeLogin(ctx context.Context, account string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "claude", "auth", "status")
	cmd.Env = append(os.Environ(), config.AccountEnv(config.TypeClaudeCode, account)...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if msg := strings.TrimSpace(string(out)); msg != "" {
		return fmt.Errorf("%w: %s", err, msg)
	}
	return err
}

// fetchClaudeLimits asks Anthropic's usage endpoint (the one behind
// Claude Code's /usage) with the account's Claude Code login. An expired
// or rejected access token is renewed first via OAuth refresh (falling back
// to Claude Code's status command when no refresh token is stored).
func fetchClaudeLimits(ctx context.Context) ([]Limit, error) {
	dir := config.AccountDir(LimitAccount(ctx))
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		dir = filepath.Join(home, ".claude")
	}
	creds, err := readClaudeCredentials(dir)
	if err != nil {
		return nil, err
	}
	refreshed := false
	if claudeLoginExpired(creds) {
		creds, err = renewClaudeLogin(ctx, dir, LimitAccount(ctx), "")
		if err != nil {
			return nil, fmt.Errorf("claude login expired: %w", err)
		}
		if claudeLoginExpired(creds) {
			return nil, errors.New("claude login expired")
		}
		refreshed = true
	}
	var usage map[string]json.RawMessage
	readUsage := func(token string) error {
		return getJSON(ctx, claudeUsageURL, map[string]string{
			"Authorization":  "Bearer " + token,
			"anthropic-beta": "oauth-2025-04-20",
		}, &usage)
	}
	err = readUsage(creds.OAuth.AccessToken)
	var statusErr httpStatusError
	if err != nil && !refreshed && creds.OAuth.RefreshToken != "" && errors.As(err, &statusErr) && statusErr.code == http.StatusUnauthorized {
		if renewed, rerr := renewClaudeLogin(ctx, dir, LimitAccount(ctx), creds.OAuth.AccessToken); rerr == nil && !claudeLoginExpired(renewed) {
			usage = nil
			err = readUsage(renewed.OAuth.AccessToken)
		}
	}
	if err != nil {
		return nil, err
	}
	var limits []Limit
	for _, w := range claudeWindows {
		var v *struct {
			Utilization float64 `json:"utilization"`
			ResetsAt    string  `json:"resets_at"`
		}
		if json.Unmarshal(usage[w.key], &v) == nil && v != nil {
			reset, _ := time.Parse(time.RFC3339Nano, v.ResetsAt)
			limits = append(limits, Limit{Name: w.name, Used: v.Utilization, ResetsAt: reset})
		}
	}
	for _, l := range claudeModelLimits(usage["limits"]) {
		if !slices.ContainsFunc(limits, func(have Limit) bool { return have.Name == l.Name }) {
			limits = append(limits, l)
		}
	}
	return limits, nil
}

// claudeGroups names a per-model limit's window as the account's own
// windows are named.
var claudeGroups = map[string]string{"session": "5h", "weekly": "Weekly"}

// claudeModelLimits reads the usage answer's limits that belong to one
// model family (a weekly one for Fable; owner, 2026-11-12). Each is tied
// to its family's name, so it shows on that family's chats only.
func claudeModelLimits(raw json.RawMessage) []Limit {
	var entries []struct {
		Group    string  `json:"group"`
		Percent  float64 `json:"percent"`
		ResetsAt string  `json:"resets_at"`
		Scope    *struct {
			Model *struct {
				Name string `json:"display_name"`
			} `json:"model"`
		} `json:"scope"`
	}
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	var limits []Limit
	for _, e := range entries {
		window, ok := claudeGroups[e.Group]
		if !ok || e.Scope == nil || e.Scope.Model == nil || e.Scope.Model.Name == "" {
			continue
		}
		reset, _ := time.Parse(time.RFC3339Nano, e.ResetsAt)
		limits = append(limits, Limit{Name: window + " " + e.Scope.Model.Name, Used: e.Percent, ResetsAt: reset, Model: e.Scope.Model.Name})
	}
	return limits
}

// mergeTurnLimits merges a turn's partial limit update into the stored
// readings for k so single-window rate_limit_event payloads do not drop
// other account windows or per-model limits. Full usage refreshes still
// replace the stored slice directly.
func mergeTurnLimits(k limitKey, limits []Limit) []Limit {
	if len(limits) == 0 {
		return nil
	}
	limitStore.Lock()
	defer limitStore.Unlock()
	prev := limitStore.byKind[k]
	if len(prev) == 0 {
		return limits
	}
	out := make([]Limit, 0, len(prev)+len(limits))
	used := make([]bool, len(limits))
	for _, old := range prev {
		if i := slices.IndexFunc(limits, func(l Limit) bool { return l.Name == old.Name }); i >= 0 {
			out = append(out, limits[i])
			used[i] = true
			continue
		}
		out = append(out, old)
	}
	for i, l := range limits {
		if !used[i] {
			out = append(out, l)
		}
	}
	return out
}

// codexSnapshot is Codex's RateLimitSnapshot.
type codexSnapshot struct {
	LimitID   *string       `json:"limitId"`
	Primary   *codexWindow  `json:"primary"`
	Secondary *codexWindow  `json:"secondary"`
	Credits   *codexCredits `json:"credits"`
}

// A nil snapshot carries no credit update. An empty snapshot clears a
// previous balance. Codex reports exact amounts as decimal strings.
type codexCredits struct {
	Balance   string `json:"balance,omitempty"`
	Unlimited bool   `json:"unlimited,omitempty"`
}

type codexWindow struct {
	UsedPercent float64 `json:"usedPercent"`
	WindowMins  int     `json:"windowDurationMins"`
	ResetsAt    int64   `json:"resetsAt"`
}

// limits turns the snapshot into limits, or nil for another quota bucket
// or a sparse update without windows.
func (s codexSnapshot) limits() []Limit {
	if s.LimitID != nil && *s.LimitID != "codex" {
		return nil
	}
	var limits []Limit
	for _, w := range []*codexWindow{s.Primary, s.Secondary} {
		if w != nil {
			limits = append(limits, Limit{Name: windowName(w.WindowMins), Used: w.UsedPercent, ResetsAt: unixTime(w.ResetsAt)})
		}
	}
	return limits
}

type codexRefillSummary struct {
	Available int `json:"availableCount"`
	Credits   []struct {
		Status    string `json:"status"`
		ExpiresAt int64  `json:"expiresAt"`
	} `json:"credits"`
}

// nextExpiry returns the soonest known expiry of an available refill.
func (r codexRefillSummary) nextExpiry(now time.Time) time.Time {
	var earliest time.Time
	if r.Available <= 0 {
		return earliest
	}
	for _, credit := range r.Credits {
		expiry := unixTime(credit.ExpiresAt)
		if credit.Status == "available" && expiry.After(now) && (earliest.IsZero() || expiry.Before(earliest)) {
			earliest = expiry
		}
	}
	return earliest
}

// fetchCodexLimits reads account/rateLimits/read from a short-lived
// `codex app-server` on the account; it makes no model request. The
// account's paid credit balance and free refills come with it.
func fetchCodexLimits(ctx context.Context) ([]Limit, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	p, err := startProcEnv("", config.AccountEnv(config.TypeCodexCLI, LimitAccount(ctx)), "codex", "app-server")
	if err != nil {
		return nil, err
	}
	defer func() {
		p.kill()
		p.finish() // Reap the short-lived usage probe as well as stopping it.
	}()
	defer p.watchCancel(ctx, p.closeInput)()
	_ = p.send(map[string]any{"id": "1", "method": "initialize", "params": map[string]any{"clientInfo": map[string]any{"name": "crush", "title": "Crush", "version": "0"}}})
	_ = p.send(map[string]any{"method": "initialized"})
	_ = p.send(map[string]any{"id": "2", "method": "account/rateLimits/read"})
	for p.lines.Scan() {
		var msg rpcMessage
		if json.Unmarshal(p.lines.Bytes(), &msg) != nil || strings.Trim(string(msg.ID), `"`) != "2" {
			continue
		}
		if msg.Error != nil {
			return nil, errors.New(msg.Error.Message)
		}
		var res struct {
			RateLimits codexSnapshot            `json:"rateLimits"`
			ByLimitID  map[string]codexSnapshot `json:"rateLimitsByLimitId"`
			Refills    codexRefillSummary       `json:"rateLimitResetCredits"`
		}
		if err := json.Unmarshal(msg.Result, &res); err != nil {
			return nil, err
		}
		windows := res.RateLimits.limits()
		ReportRefills(ctx, res.Refills.Available)
		if reading, ok := ctx.Value(limitReadingKey{}).(*sharedLimits); ok {
			reading.RefillExpiresAt = res.Refills.nextExpiry(time.Now())
			reading.Credits = res.RateLimits.Credits
			if reading.Credits == nil {
				reading.Credits = res.ByLimitID["codex"].Credits
			}
		}
		return windows, nil
	}
	return nil, exitError("codex", p)
}

// ConsumeRefill spends one of a Codex account's free refills (OpenAI's
// rate-limit reset credits), then reads its limits again. It reports what
// Codex says happened: "reset", "nothingToReset", "noCredit" or
// "alreadyRedeemed".
func ConsumeRefill(ctx context.Context, account string) (string, error) {
	outcome, err := consumeRefill(ctx, account)
	if err == nil {
		// The numbers after the refill: an earlier shared reading is old.
		_, _ = RefreshAccountLimits(freshLimits(ctx), config.TypeCodexCLI, account, true)
	}
	return outcome, err
}

// consumeRefill is the refill request; tests replace it.
var consumeRefill = func(ctx context.Context, account string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p, err := startProcEnv("", config.AccountEnv(config.TypeCodexCLI, account), "codex", "app-server")
	if err != nil {
		return "", err
	}
	defer func() {
		p.kill()
		p.finish()
	}()
	defer p.watchCancel(ctx, p.closeInput)()
	_ = p.send(map[string]any{"id": "1", "method": "initialize", "params": map[string]any{"clientInfo": map[string]any{"name": "crush", "title": "Crush", "version": "0"}}})
	_ = p.send(map[string]any{"method": "initialized"})
	_ = p.send(map[string]any{"id": "2", "method": "account/rateLimitResetCredit/consume", "params": map[string]any{"idempotencyKey": uuid.NewString()}})
	for p.lines.Scan() {
		var msg rpcMessage
		if json.Unmarshal(p.lines.Bytes(), &msg) != nil || strings.Trim(string(msg.ID), `"`) != "2" {
			continue
		}
		if msg.Error != nil {
			return "", errors.New(msg.Error.Message)
		}
		var res struct {
			Outcome string `json:"outcome"`
		}
		if err := json.Unmarshal(msg.Result, &res); err != nil {
			return "", err
		}
		return res.Outcome, nil
	}
	return "", exitError("codex", p)
}

// SetConsumeRefillForTest replaces the refill request until restore runs.
func SetConsumeRefillForTest(fn func(ctx context.Context, account string) (string, error)) (restore func()) {
	saved := consumeRefill
	consumeRefill = fn
	return func() { consumeRefill = saved }
}

type httpStatusError struct {
	url    string
	code   int
	status string
}

func (e httpStatusError) Error() string {
	return fmt.Sprintf("%s: %s", e.url, e.status)
}

func getJSON(ctx context.Context, url string, headers map[string]string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	for k, val := range headers {
		req.Header.Set(k, val)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		after, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return refusedError{msg: fmt.Sprintf("%s: %s", url, resp.Status), after: time.Duration(after) * time.Second}
	}
	if resp.StatusCode != http.StatusOK {
		return httpStatusError{url: url, code: resp.StatusCode, status: resp.Status}
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func unixTime(sec int64) time.Time {
	if sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}
