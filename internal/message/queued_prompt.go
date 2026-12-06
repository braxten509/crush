package message

// QueuedPrompt is a prompt withdrawn before an agent took ownership of it.
type QueuedPrompt struct {
	Prompt            string
	SubmissionID      string
	QuestionMessageID string `json:"-"`
	// FallbackContinue is the fallback order's "continue" after a model
	// switch (TextContent.Fallback).
	FallbackContinue bool `json:"-"`
	Attachments      []Attachment
}
