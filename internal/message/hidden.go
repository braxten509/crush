package message

import "context"

type hiddenUserMessageKey struct{}

// WithHiddenUserMessage marks a generated continuation for model history only.
func WithHiddenUserMessage(ctx context.Context) context.Context {
	return context.WithValue(ctx, hiddenUserMessageKey{}, true)
}

// HiddenUserMessage reports whether the caller requested a hidden continuation.
func HiddenUserMessage(ctx context.Context) bool {
	hidden, _ := ctx.Value(hiddenUserMessageKey{}).(bool)
	return hidden
}

type fallbackContinueKey struct{}

// WithFallbackContinue marks the "continue" the fallback order sends after
// moving a chat to another model, so seamless switching can hide it.
func WithFallbackContinue(ctx context.Context) context.Context {
	return context.WithValue(ctx, fallbackContinueKey{}, true)
}

// FallbackContinue reports whether the caller is the fallback order's
// "continue" after a model switch.
func FallbackContinue(ctx context.Context) bool {
	on, _ := ctx.Value(fallbackContinueKey{}).(bool)
	return on
}
