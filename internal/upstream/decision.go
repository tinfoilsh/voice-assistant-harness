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
	// A decision asks one yes-or-no question, under this name.
	decisionQuestion  = "question"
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

// Decide returns how likely the answer to a yes-or-no question about a text
// is yes.
func (c *caller) Decide(ctx context.Context, request voice.DecisionRequest) (float64, error) {
	payload, err := json.Marshal(decisionBody{Model: request.Model, Input: request.Input, Questions: []decisionItem{
		{Type: decisionPredicate, Name: decisionQuestion, Instructions: request.Question},
	}})
	if err != nil {
		return 0, err
	}
	response, err := c.post(ctx, decisionPath, bytes.NewReader(payload))
	if err != nil {
		return 0, fmt.Errorf("the decision model could not be reached: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0, refusal("the decision model", response)
	}
	var decoded decisionAnswers
	if err := json.NewDecoder(io.LimitReader(response.Body, decisionBytes)).Decode(&decoded); err != nil {
		return 0, fmt.Errorf("the decision model's answer could not be read: %w", err)
	}
	for _, answer := range decoded.Answers {
		if answer.Name == decisionQuestion && answer.Probability != nil {
			return *answer.Probability, nil
		}
	}
	return 0, errors.New("the decision model gave no probability")
}
