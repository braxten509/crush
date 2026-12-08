package chatsearch

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

const (
	defaultChunkChars   = 4000
	defaultChunkOverlap = 400
)

// MessageRecord holds one raw message row read from a project's crush.db.
type MessageRecord struct {
	Role  string
	Parts string
}

type rawPart struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

type textPartData struct {
	Text string `json:"text"`
}

// ExtractChatText extracts plain conversation text from user and assistant
// messages, skipping tool calls, tool results, images, and reasoning.
func ExtractChatText(messages []MessageRecord) string {
	var b strings.Builder
	for _, msg := range messages {
		if msg.Role != "user" && msg.Role != "assistant" {
			continue
		}
		if strings.TrimSpace(msg.Parts) == "" {
			continue
		}
		var parts []rawPart
		if err := json.Unmarshal([]byte(msg.Parts), &parts); err != nil {
			continue
		}
		var msgText strings.Builder
		for _, p := range parts {
			if p.Type != "text" {
				continue
			}
			var td textPartData
			if err := json.Unmarshal(p.Data, &td); err != nil {
				continue
			}
			t := strings.TrimSpace(td.Text)
			if t == "" {
				continue
			}
			if msgText.Len() > 0 {
				msgText.WriteString("\n")
			}
			msgText.WriteString(t)
		}
		if msgText.Len() == 0 {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		if msg.Role == "user" {
			b.WriteString("User: ")
		} else {
			b.WriteString("Assistant: ")
		}
		b.WriteString(msgText.String())
	}
	return b.String()
}

// ContentHash returns a stable SHA-256 hex digest of a chat's title and text.
func ContentHash(title, text string) string {
	h := sha256.New()
	h.Write([]byte(title))
	h.Write([]byte{0})
	h.Write([]byte(text))
	return hex.EncodeToString(h.Sum(nil))
}

// ChunkText splits conversation text into overlapping chunks sized for
// embedding, prepending the chat title to the first chunk.
func ChunkText(title, text string, maxChars, overlap int) []string {
	if maxChars <= 0 {
		maxChars = defaultChunkChars
	}
	if overlap < 0 || overlap >= maxChars {
		overlap = defaultChunkOverlap
		if overlap >= maxChars {
			overlap = maxChars / 4
		}
	}

	title = strings.TrimSpace(title)
	text = strings.TrimSpace(text)
	full := text
	if title != "" {
		if full != "" {
			full = "Title: " + title + "\n\n" + full
		} else {
			full = "Title: " + title
		}
	}
	if full == "" {
		return nil
	}

	runes := []rune(full)
	if len(runes) <= maxChars {
		return []string{full}
	}

	var chunks []string
	start := 0
	for start < len(runes) {
		end := start + maxChars
		if end >= len(runes) {
			chunk := strings.TrimSpace(string(runes[start:]))
			if chunk != "" {
				chunks = append(chunks, chunk)
			}
			break
		}

		// Prefer breaking on a paragraph, line, or word boundary.
		cut := findSplitPoint(runes, start, end)
		chunk := strings.TrimSpace(string(runes[start:cut]))
		if chunk != "" {
			chunks = append(chunks, chunk)
		}
		next := cut - overlap
		if next <= start {
			next = cut
		}
		start = next
	}
	return chunks
}

func findSplitPoint(runes []rune, start, end int) int {
	minCut := start + (end-start)/2
	// Prefer double newline.
	for i := end; i > minCut+1; i-- {
		if runes[i-1] == '\n' && runes[i-2] == '\n' {
			return i
		}
	}
	// Then single newline.
	for i := end; i > minCut; i-- {
		if runes[i-1] == '\n' {
			return i
		}
	}
	// Then whitespace.
	for i := end; i > minCut; i-- {
		if runes[i-1] == ' ' || runes[i-1] == '\t' {
			return i
		}
	}
	return end
}
