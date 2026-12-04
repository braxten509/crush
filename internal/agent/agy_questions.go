// AGY sends plain strings for choices. Deliver its questions through the same
// asynchronous form as crush ask, so answers can arrive after AGY's turn ends.
package agent

import (
	"encoding/json"
	"fmt"

	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/question"
)

func (h *taskHub) askAGY(sessionID, input string) error {
	var native struct {
		Questions []struct {
			Question string   `json:"question"`
			Options  []string `json:"options"`
			Multi    bool     `json:"is_multi_select"`
		} `json:"questions"`
	}
	if err := json.Unmarshal([]byte(input), &native); err != nil {
		return err
	}
	var params tools.QuestionParams
	for _, q := range native.Questions {
		item := tools.QuestionItem{Question: q.Question}
		switch {
		case len(q.Options) == 0:
			item.Type, item.Description = string(question.TypeFreeText), "Enter your answer."
		case q.Multi:
			item.Type, item.Description = string(question.TypeMultiChoice), "Select any that apply."
		default:
			item.Type, item.Description = string(question.TypeSingleChoice), "Select one answer."
		}
		for i, label := range q.Options {
			// The answer delivered to AGY contains choice IDs. Include the
			// original label so it also makes sense after a model switch.
			item.Choices = append(item.Choices, tools.QuestionChoice{ID: fmt.Sprintf("%d. %s", i+1, label), Label: label})
		}
		params.Questions = append(params.Questions, item)
	}
	data, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return h.ask(TaskRequest{Session: sessionID, Ask: data})
}
