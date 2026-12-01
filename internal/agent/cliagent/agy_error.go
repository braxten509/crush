// AGY can put the model's quota refusal inside a generic ACP error.
package cliagent

import (
	"encoding/json"
	"regexp"
	"strings"
)

var agyRateStatus = regexp.MustCompile(`(?i)\b(resource_?exhausted|http\s+429|too many requests)\b`)

// agyQuotaError returns quota details suitable for the existing fallback and
// reset-time logic. All other errors retain their original ACP message.
func (r *acpRun) agyQuotaError(id string, msg rpcMessage) string {
	if msg.Error.Code == -32800 { // ACP request cancelled
		return ""
	}
	var quota agyQuota
	quota.read(msg.Error.Message)
	var details any
	if json.Unmarshal(msg.Error.Data, &details) == nil {
		quota.read(details)
	}
	if msg.Error.Code == 429 {
		quota.rateLimited = true
	}
	if reason := quota.reason(); reason != "" {
		return reason
	}
	if id != acpPromptID && !strings.HasPrefix(id, "steer-") {
		return ""
	}
	if msg.Error.Code != -32603 || !strings.EqualFold(strings.TrimSpace(msg.Error.Message), "Internal error") {
		return ""
	}
	if r.warnMsg != "" {
		return r.warnMsg
	}
	// Some versions log the transport failure while replying "Internal error".
	// Use only this process's model-execution failure, never arbitrary log text.
	lines := strings.Split(r.p.stderr.String(), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if _, cause, ok := strings.Cut(line, "generating and executing: transport error "); ok {
			quota.read(cause)
			return quota.reason()
		}
	}
	return ""
}

type agyQuota struct {
	message, reset string
	rateLimited    bool
}

func (q agyQuota) reason() string {
	message := q.message
	if message == "" {
		if !q.rateLimited {
			return ""
		}
		message = "Rate limit reached"
	}
	if q.reset != "" && !agyResetWarningPattern.MatchString(message) {
		return message + ". " + q.reset
	}
	return message
}

func (q *agyQuota) read(detail any) {
	switch v := detail.(type) {
	case string:
		text := strings.TrimSpace(v)
		reset := agyResetWarningPattern.FindStringIndex(text)
		if reset != nil && q.reset == "" {
			q.reset = text[reset[0]:]
		}
		if MatchesUsageLimitText(text) && (q.message == "" || reset != nil) {
			q.message = text
		}
		if agyRateStatus.MatchString(text) {
			q.rateLimited = true
		}
	case map[string]any:
		// Error data may wrap the upstream error. Ignore request payloads.
		for _, key := range []string{"message", "details", "detail", "error", "cause", "reason", "status"} {
			q.read(v[key])
		}
		if v["code"] == float64(429) {
			q.rateLimited = true
		}
	case []any:
		for _, item := range v {
			q.read(item)
		}
	}
}
