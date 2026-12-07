package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/tinfoilsh/voice-assistant-harness/internal/voice"
)

const (
	decisionPath = "/v1/decisions"
	// A decision asks yes-or-no questions.
	decisionPredicate = "predicate"
	decisionBytes     = 64 << 10
)

type decisionBody struct {
	Model     string         `json:"model"`
	Input     string         `json:"input"`
	Questions []decisionItem `json:"questions"`
}

type decisionItem struct {
	Type         string `json:"type"`
	Name         string `json:"name"`
	Instructions string `json:"instructions"`
}

type decisionAnswers struct {
	Answers []struct {
		Name        string   `json:"name"`
		Probability *float64 `json:"probability"`
	} `json:"answers"`
}

// Decide returns, for each yes-or-no question about a text, how likely its
// answer is yes.
func (c *caller) Decide(ctx context.Context, request voice.DecisionRequest) (map[string]float64, error) {
	questions := make([]decisionItem, len(request.Questions))
	for index, question := range request.Questions {
		questions[index] = decisionItem{Type: decisionPredicate, Name: question.Name, Instructions: question.Instructions}
	}
	payload, err := json.Marshal(decisionBody{Model: request.Model, Input: request.Input, Questions: questions})
	if err != nil {
		return nil, err
	}
	response, err := c.post(ctx, decisionPath, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("the decision model could not be reached: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, refusal("the decision model", response)
	}
	var decoded decisionAnswers
	if err := json.NewDecoder(io.LimitReader(response.Body, decisionBytes)).Decode(&decoded); err != nil {
		return nil, fmt.Errorf("the decision model's answer could not be read: %w", err)
	}
	answers := map[string]float64{}
	for _, answer := range decoded.Answers {
		if answer.Probability != nil {
			answers[answer.Name] = *answer.Probability
		}
	}
	for _, question := range request.Questions {
		if _, answered := answers[question.Name]; !answered {
			return nil, errors.New("the decision model gave no probability")
		}
	}
	return answers, nil
}
