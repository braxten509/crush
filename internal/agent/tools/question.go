package tools

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/question"
)

const QuestionToolName = "question"

//go:embed question.md
var questionDescription string

// QuestionParams defines the parameters for the question tool.
type QuestionParams struct {
	Questions          []QuestionItem `json:"questions" description:"List of questions to present. Single item = no tabs, multiple = tabbed form."`
	ConfirmTitle       string         `json:"confirm_title,omitempty" description:"Title for the confirmation tab. Required for multi-question batches."`
	ConfirmDescription string         `json:"confirm_description,omitempty" description:"Description for the confirmation tab. Required for multi-question batches."`
}

// UnmarshalJSON handles models that double-serialize the questions field as a
// JSON string instead of a native array.
func (p *QuestionParams) UnmarshalJSON(data []byte) error {
	type Alias QuestionParams
	aux := &struct {
		Questions json.RawMessage `json:"questions"`
		*Alias
	}{
		Alias: (*Alias)(p),
	}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if len(aux.Questions) == 0 {
		return nil
	}
	// Try array first.
	if err := json.Unmarshal(aux.Questions, &p.Questions); err != nil {
		// Fall back to string-encoded JSON array.
		var s string
		if err2 := json.Unmarshal(aux.Questions, &s); err2 != nil {
			return err
		}
		if err2 := json.Unmarshal([]byte(strings.TrimSpace(s)), &p.Questions); err2 != nil {
			return fmt.Errorf("questions must be an array: %w", err2)
		}
	}
	return nil
}

// QuestionItem is a single question from the tool input.
type QuestionItem struct {
	Label       string           `json:"label,omitempty" description:"Short tab header label (3 words max)."`
	Type        string           `json:"type" description:"The type of question: yes_no, single_choice, multi_choice, or free_text"`
	Question    string           `json:"question" description:"The question text"`
	Description string           `json:"description" description:"Required markdown description shown below the question"`
	Choices     []QuestionChoice `json:"choices,omitempty" description:"List of choices"`
	Options     []QuestionChoice `json:"options,omitempty"` // alias for Choices
}

// GetChoices returns choices, preferring the Choices field over Options.
func (q QuestionItem) GetChoices() []QuestionChoice {
	if len(q.Choices) > 0 {
		return q.Choices
	}
	return q.Options
}

// QuestionChoice represents a selectable option.
type QuestionChoice struct {
	ID          string `json:"id" description:"Unique identifier for this choice"`
	Label       string `json:"label" description:"Display text for this choice"`
	Description string `json:"description,omitempty" description:"Optional description for this choice"`
	Image       string `json:"image,omitempty" description:"Optional absolute path to a PNG sketch of this choice, shown while it is under the cursor"`
	Audio       string `json:"audio,omitempty" description:"Optional absolute path to an audio file (.mp3, .wav, .m4a, .aac, .ogg, or .flac) that the user can play in the form"`
	Video       string `json:"video,omitempty" description:"Optional absolute path to a video file (.mp4, .webm, or .mov) shown beside the answers while this choice is under the cursor"`
}

// NewQuestionTool creates a new question tool.
func NewQuestionTool(svc question.Service) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		QuestionToolName,
		questionDescription,
		func(ctx context.Context, params QuestionParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			sessionID := GetSessionFromContext(ctx)

			questions, err := BuildQuestions(params)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}

			req := question.Request{
				SessionID:          sessionID,
				ToolCallID:         call.ID,
				Questions:          questions,
				ConfirmTitle:       params.ConfirmTitle,
				ConfirmDescription: params.ConfirmDescription,
			}

			answers, err := svc.Ask(ctx, req)
			if err != nil {
				if errors.Is(err, question.ErrCancelled) {
					resp := fantasy.NewTextErrorResponse("User cancelled this question")
					resp.StopTurn = true
					return resp, nil
				}
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}

			return formatAnswers(answers, questions)
		},
	)
}

// BuildQuestions checks the tool input and converts it to questions.
func BuildQuestions(params QuestionParams) ([]question.Question, error) {
	if len(params.Questions) == 0 {
		return nil, errors.New("at least one question is required")
	}
	if len(params.Questions) > question.MaxQuestions {
		return nil, fmt.Errorf("exceeds maximum of %d questions per batch (got %d). Split into multiple batches and tell the user there will be follow-up questions", question.MaxQuestions, len(params.Questions))
	}
	questions := make([]question.Question, len(params.Questions))
	for i, item := range params.Questions {
		qType := question.Type(item.Type)
		if qType != question.TypeYesNo && qType != question.TypeSingleChoice && qType != question.TypeMultiChoice && qType != question.TypeFreeText {
			label := item.Label
			if label == "" {
				label = item.Question
			}
			return nil, fmt.Errorf("question %d [%s]: invalid type %q (must be yes_no, single_choice, multi_choice, or free_text)", i+1, label, item.Type)
		}
		questions[i] = question.Question{
			Type:        qType,
			Label:       item.Label,
			Text:        item.Question,
			Description: item.Description,
			Choices:     convertChoices(item.GetChoices()),
		}
	}
	return questions, nil
}

// FormatAnswers writes the user's answers out for the agent.
func FormatAnswers(answers []question.Answer, questions []question.Question) string {
	resp, _ := formatAnswers(answers, questions)
	return resp.Content
}

func convertChoices(in []QuestionChoice) []question.Choice {
	out := make([]question.Choice, len(in))
	for i, c := range in {
		out[i] = question.Choice{ID: c.ID, Label: c.Label, Description: c.Description, Image: c.Image, Audio: c.Audio, Video: c.Video}
	}
	return out
}

// SaveAnnotatedImage writes a marked-up choice picture to Crush's attachment
// cache so both native models and CLI agents can read it by path.
func SaveAnnotatedImage(img question.AnnotatedImage) (string, error) {
	if len(img.Data) == 0 {
		return "", errors.New("annotated image is empty")
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("annotated image cache: %w", err)
	}
	dir := filepath.Join(cache, "crush", "attachments")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("annotated image cache: %w", err)
	}
	ext := ".png"
	switch strings.ToLower(strings.TrimSpace(img.MIMEType)) {
	case "image/jpeg", "image/jpg":
		ext = ".jpg"
	case "image/webp":
		ext = ".webp"
	}
	path := filepath.Join(dir, fmt.Sprintf("%x%s", sha256.Sum256(img.Data), ext))
	if err := os.WriteFile(path, img.Data, 0o600); err != nil {
		return "", fmt.Errorf("saving annotated image: %w", err)
	}
	return path, nil
}

// formatAnswers converts answers into a tool response string for the LLM.
func formatAnswers(answers []question.Answer, questions []question.Question) (fantasy.ToolResponse, error) {
	var b strings.Builder
	for i, answer := range answers {
		if i > 0 {
			b.WriteString("\n\n")
		}
		if i < len(questions) {
			fmt.Fprintf(&b, "Q%d: %s\n", i+1, questions[i].Text)
		}
		formatted, _ := formatAnswer(&answer, question.Type(""))
		b.WriteString(formatted.Content)
	}
	return fantasy.NewTextResponse(b.String()), nil
}

// formatAnswer formats a single answer for the LLM.
func formatAnswer(answer *question.Answer, _ question.Type) (fantasy.ToolResponse, error) {
	var b strings.Builder

	switch {
	case answer.Yes != nil:
		if *answer.Yes {
			b.WriteString("User answered: yes")
		} else {
			b.WriteString("User answered: no")
		}
	case len(answer.SelectedIDs) > 0 || answer.FillInText != "":
		// Selections and free-text can coexist for multi-choice;
		// report both so the model sees the complete answer.
		var parts []string
		if len(answer.SelectedIDs) > 0 {
			data, _ := json.Marshal(answer.SelectedIDs)
			parts = append(parts, fmt.Sprintf("User selected: %s", string(data)))
		}
		if answer.FillInText != "" {
			parts = append(parts, fmt.Sprintf("User provided: %s", answer.FillInText))
		}
		b.WriteString(strings.Join(parts, "\n"))
	case len(answer.AnnotatedImages) > 0:
		b.WriteString("User annotated choice image(s)")
	default:
		b.WriteString("User skipped this question")
	}

	if len(answer.Notes) > 0 {
		b.WriteString("\n\nNotes:")
		for _, key := range slices.Sorted(maps.Keys(answer.Notes)) {
			note := answer.Notes[key]
			if key == "_question" {
				fmt.Fprintf(&b, "\n- %s", note)
			} else {
				fmt.Fprintf(&b, "\n- [%s]: %s", key, note)
			}
		}
	}

	if len(answer.AnnotatedImages) > 0 {
		var saved []string
		for _, key := range slices.Sorted(maps.Keys(answer.AnnotatedImages)) {
			path, err := SaveAnnotatedImage(answer.AnnotatedImages[key])
			if err != nil {
				continue
			}
			saved = append(saved, fmt.Sprintf("- [%s]: %s", key, path))
		}
		if len(saved) > 0 {
			b.WriteString("\n\nAnnotated images (open with your file-reading tool to see the user's markings):")
			for _, line := range saved {
				b.WriteString("\n")
				b.WriteString(line)
			}
		}
	}

	return fantasy.NewTextResponse(b.String()), nil
}
