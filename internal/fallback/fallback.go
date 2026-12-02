// Package fallback decides where chats go when an account runs out, by the
// user's fallback order (options.fallback): use blocks run chats on an
// account and model, wait blocks wait for an account to refill, refill
// blocks spend a Codex account's free refill. A use block names a model, or
// keeps the chat's own one on another sign-in of its tool (Keep). It only
// decides; the agent's coordinator carries the decisions out.
package fallback

import (
	"slices"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/config"
)

// Account is one sign-in: a tool and an options.accounts ID ("" for the
// tool's own login).
type Account struct {
	Kind catwalk.Type
	ID   string
}

// Reading is what is known of an account's usage now.
type Reading struct {
	// Known is false before any reading: the account counts as having room.
	Known bool
	// Used is the fullest window's percent used, 0-100.
	Used float64
	// OpenAt is when every full window has reset; zero when none is full
	// or the time is unknown.
	OpenAt time.Time
	// Refills is how many free refills the account has (Codex).
	Refills int
}

// Readings reads an account's usage as it counts for a model: the limits
// the whole account shares and the model's own ("" reads only the shared
// ones). An account whose Fable ran out still has room for its Opus.
type Readings func(acct Account, model string, moveAt float64) Reading

// readBlock is the usage that counts for block b: its account's, for its
// model.
func readBlock(read Readings, b config.FallbackBlock, kindOf KindOf) Reading {
	return read(BlockAccount(b, kindOf), b.Model, b.MoveAtPercent)
}

// Kind is what an Action does.
type Kind int

const (
	// Stay keeps the chat where it is.
	Stay Kind = iota
	// Switch moves the chat to Block.
	Switch
	// Wait pauses the chat until Until, then moves it to Block.
	Wait
	// Refill spends one of Account's free refills, then moves the chat
	// to Block.
	Refill
)

// Action is a decision.
type Action struct {
	Kind    Kind
	Block   int
	Until   time.Time
	Account Account
	// Return is set when a wait block sent the chat on meanwhile: the chat
	// comes back to Return.Block once Return.At has come and its account
	// has room.
	Return *Return
}

// Return is a planned way back to a block whose account is refilling.
type Return struct {
	Block int
	At    time.Time
}

// KindOf names the tool behind a provider ID.
type KindOf func(provider string) catwalk.Type

// BlockAccount is the account a block runs on or watches.
func BlockAccount(b config.FallbackBlock, kindOf KindOf) Account {
	kind := b.Kind
	if b.Type == config.FallbackUse && !b.KeepModel {
		kind = kindOf(b.Provider)
	}
	return Account{Kind: kind, ID: b.Account}
}

// Keep fills in the keep-model use blocks of the order a chat on cur
// follows, start being the model it started on (Chosen). Such a block runs
// cur's provider, model and effort on its own sign-in when cur is on the
// block's tool. When the chat has moved on to another tool but started on
// this one, the block takes it back to the model it started on, so a later
// or "come back" block of the first tool still works. Any other keep-model
// block stays as it is, and the order passes it by (passedBy). The order's
// own blocks are not changed: the filled-in ones are copies.
func Keep(order config.FallbackOrder, kindOf KindOf, cur config.SelectedModel, startProvider, startModel string) config.FallbackOrder {
	if !slices.ContainsFunc(order.Blocks, func(b config.FallbackBlock) bool { return b.Type == config.FallbackUse && b.KeepModel }) {
		return order
	}
	curKind, startKind := kindOf(cur.Provider), kindOf(startProvider)
	order.Blocks = slices.Clone(order.Blocks)
	for i, b := range order.Blocks {
		if b.Type != config.FallbackUse || !b.KeepModel || b.Kind == "" {
			continue
		}
		switch b.Kind {
		case curKind:
			b.Provider, b.Model, b.Effort = cur.Provider, cur.Model, cur.ReasoningEffort
		case startKind:
			b.Provider, b.Model, b.Effort = startProvider, startModel, ""
		default:
			continue
		}
		b.KeepModel, b.Kind = false, ""
		order.Blocks[i] = b
	}
	return order
}

// passedBy reports whether the order passes a block by: a keep-model block
// Keep did not fill in, as the chat is on another tool.
func passedBy(b config.FallbackBlock) bool {
	return b.Type == config.FallbackUse && b.KeepModel
}

// Chosen is the model a chat started on: the one the user picked, which
// the order's own switches keep (config.SelectedModel.ChosenModel).
func Chosen(m config.SelectedModel) (provider, model string) {
	if m.ChosenModel != "" {
		return m.ChosenProvider, m.ChosenModel
	}
	return m.Provider, m.Model
}

// For is the order a chat that started on provider and model follows: that
// model's own list, else the list of every other model.
func For(order config.FallbackOrder, provider, model string) config.FallbackOrder {
	out := config.FallbackOrder{On: order.On, Blocks: order.Blocks}
	for _, l := range order.Lists {
		if l.Provider == provider && l.Model == model {
			out.Blocks = l.Blocks
			break
		}
	}
	return out
}

// Position is the use block a chat on this model is at: the first use
// block with the same provider, model and account, else the first with the
// same tool and account; -1 when the order does not hold the chat.
func Position(order config.FallbackOrder, kindOf KindOf, m config.SelectedModel) int {
	if !order.On {
		return -1
	}
	kind := kindOf(m.Provider)
	loose := -1
	for i, b := range order.Blocks {
		if b.Type != config.FallbackUse || passedBy(b) || b.Account != m.Account {
			continue
		}
		if b.Provider == m.Provider && b.Model == m.Model {
			return i
		}
		if loose < 0 && kind != "" && kindOf(b.Provider) == kind {
			loose = i
		}
	}
	return loose
}

// Full reports whether an account has no room left for a block that moves
// on at moveAt percent (0: only when it runs out).
func Full(r Reading, moveAt float64) bool {
	if !r.Known {
		return false
	}
	if r.Used >= 100 {
		return true
	}
	return moveAt > 0 && r.Used >= moveAt
}

// useBlockFor is the first use block on acct, or -1.
func useBlockFor(order config.FallbackOrder, kindOf KindOf, acct Account) int {
	for i, b := range order.Blocks {
		if b.Type == config.FallbackUse && !passedBy(b) && BlockAccount(b, kindOf) == acct {
			return i
		}
	}
	return -1
}

// OnOut decides where a chat at block `at` goes once its account ran out
// (or passed the block's own limit). noRefill lists accounts whose refill
// already failed this time, so they are not tried again.
func OnOut(order config.FallbackOrder, kindOf KindOf, at int, read Readings, now time.Time, noRefill map[Account]bool) Action {
	if at < 0 || at >= len(order.Blocks) {
		return Action{Kind: Stay}
	}
	if b := order.Blocks[at]; b.Type == config.FallbackUse && b.RefillFirst {
		acct := BlockAccount(b, kindOf)
		if !noRefill[acct] && readBlock(read, b, kindOf).Refills > 0 {
			return Action{Kind: Refill, Account: acct, Block: at}
		}
	}
	if k := comeBackWithRoom(order, kindOf, at, read); k >= 0 {
		return Action{Kind: Switch, Block: k}
	}
	return next(order, kindOf, at, read, now, noRefill)
}

// FromStart follows the saved list for a chat whose account is outside it.
func FromStart(order config.FallbackOrder, kindOf KindOf, read Readings, now time.Time, noRefill map[Account]bool) Action {
	return next(order, kindOf, -1, read, now, noRefill)
}

func next(order config.FallbackOrder, kindOf KindOf, at int, read Readings, now time.Time, noRefill map[Account]bool) Action {
	var ret *Return
	for j := at + 1; j < len(order.Blocks); j++ {
		b := order.Blocks[j]
		acct := BlockAccount(b, kindOf)
		switch b.Type {
		case config.FallbackUse:
			if !passedBy(b) && !Full(readBlock(read, b, kindOf), b.MoveAtPercent) {
				return Action{Kind: Switch, Block: j, Return: ret}
			}
		case config.FallbackRefill:
			target := useBlockFor(order, kindOf, acct)
			if target >= 0 && !noRefill[acct] && readBlock(read, order.Blocks[target], kindOf).Refills > 0 {
				return Action{Kind: Refill, Account: acct, Block: target, Return: ret}
			}
		case config.FallbackWait:
			target := useBlockFor(order, kindOf, acct)
			if target < 0 || ret != nil {
				continue // nothing to wait for, or already waiting for another
			}
			// The wait is for the model the chat would run there.
			r := readBlock(read, order.Blocks[target], kindOf)
			if target != at && !Full(r, order.Blocks[target].MoveAtPercent) {
				return Action{Kind: Switch, Block: target}
			}
			if r.OpenAt.IsZero() {
				continue // no known refill time to wait for
			}
			if b.MaxWaitMinutes > 0 && r.OpenAt.Sub(now) > time.Duration(b.MaxWaitMinutes)*time.Minute {
				continue
			}
			if b.Meanwhile == config.FallbackMeanwhileNext {
				ret = &Return{Block: target, At: r.OpenAt}
				continue
			}
			return Action{Kind: Wait, Block: target, Until: r.OpenAt}
		}
	}
	return firstAvailable(order, kindOf, at, read, now)
}

// Once the normal fallback choices run out, compare every usable block.
// Prefer the current account on a tie, then the order in the settings.
func firstAvailable(order config.FallbackOrder, kindOf KindOf, at int, read Readings, now time.Time) Action {
	best := Action{Kind: Stay}
	for i, b := range order.Blocks {
		if b.Type != config.FallbackUse || passedBy(b) {
			continue
		}
		r := readBlock(read, b, kindOf)
		if i != at && r.Known && !Full(r, b.MoveAtPercent) {
			return Action{Kind: Switch, Block: i}
		}
		if !r.OpenAt.After(now) {
			continue
		}
		if best.Kind == Stay || r.OpenAt.Before(best.Until) || (i == at && r.OpenAt.Equal(best.Until)) {
			best = Action{Kind: Wait, Block: i, Until: r.OpenAt}
		}
	}
	return best
}

// comeBackWithRoom is the first earlier block marked "come back" whose
// account has room, or -1.
func comeBackWithRoom(order config.FallbackOrder, kindOf KindOf, at int, read Readings) int {
	for k := range at {
		b := order.Blocks[k]
		if b.Type == config.FallbackUse && b.ComeBack && !passedBy(b) && !Full(readBlock(read, b, kindOf), b.MoveAtPercent) {
			return k
		}
	}
	return -1
}

// BeforeTurn decides, as a turn starts on block `at`, whether the chat
// should move first. It moves only once the block's own account has no
// room left (out, or past the block's own limit; owner, 2026-10-25: never
// move up while the chat's account still has room): back along a planned
// return, back to an earlier block marked "come back" whose account has
// room, or on down the order.
func BeforeTurn(order config.FallbackOrder, kindOf KindOf, at int, ret *Return, read Readings, now time.Time) Action {
	if at < 0 || at >= len(order.Blocks) {
		return Action{Kind: Stay}
	}
	if b := order.Blocks[at]; b.Type != config.FallbackUse || !Full(readBlock(read, b, kindOf), b.MoveAtPercent) {
		return Action{Kind: Stay}
	}
	if ret != nil && ret.Block != at && ret.Block >= 0 && ret.Block < len(order.Blocks) && !now.Before(ret.At) {
		b := order.Blocks[ret.Block]
		if !passedBy(b) && !Full(readBlock(read, b, kindOf), b.MoveAtPercent) {
			return Action{Kind: Switch, Block: ret.Block}
		}
	}
	if act := OnOut(order, kindOf, at, read, now, nil); act.Kind == Switch || act.Kind == Refill {
		return act
	}
	return Action{Kind: Stay}
}

// Model is the model a use block runs.
func Model(b config.FallbackBlock) config.SelectedModel {
	return config.SelectedModel{Provider: b.Provider, Model: b.Model, ReasoningEffort: b.Effort, Account: b.Account}
}
