package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/tinfoilsh/confidential-voice-harness/internal/voice"
)

const (
	chatPath = "/v1/chat/completions"
	// chatIdle is how long a model turn may stay silent.
	chatIdle = 45 * time.Second
	// maxChatEvent bounds one event of the model's stream.
	maxChatEvent = 1 << 20
	sseData      = "data:"
	sseDone      = "[DONE]"
)

type chatBody struct {
	Model           string            `json:"model"`
	Messages        []voice.Message   `json:"messages"`
	Stream          bool              `json:"stream"`
	StreamOptions   chatStreamOptions `json:"stream_options"`
	MaxTokens       int               `json:"max_tokens"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
	Tools           []json.RawMessage `json:"tools,omitempty"`
}

type chatStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatChunk struct {
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		CompletionTokensDetails struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
}

func (c *caller) Chat(ctx context.Context, request voice.ChatRequest, delta func(voice.ChatDelta)) (voice.ChatResult, error) {
	payload, err := json.Marshal(chatBody{
		Model: request.Model, Messages: request.Messages, Stream: true, StreamOptions: chatStreamOptions{IncludeUsage: true},
		MaxTokens: request.MaxTokens, ReasoningEffort: request.ReasoningEffort, Tools: request.Tools,
	})
	if err != nil {
		return voice.ChatResult{}, err
	}
	ctx, watch, done := watchIdle(ctx, chatIdle)
	defer done()
	response, err := c.post(ctx, chatPath, bytes.NewReader(payload))
	if err != nil {
		return voice.ChatResult{}, fmt.Errorf("the language model could not be reached: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return voice.ChatResult{}, refusal("the language model", response)
	}
	var result voice.ChatResult
	calls := map[int]*voice.ToolCall{}
	events := bufio.NewScanner(response.Body)
	events.Buffer(nil, maxChatEvent)
	for events.Scan() {
		watch.touch()
		data, found := strings.CutPrefix(events.Text(), sseData)
		if !found {
			continue
		}
		data = strings.TrimSpace(data)
		if data == sseDone {
			break
		}
		var chunk chatChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return voice.ChatResult{}, errors.New("the language model sent an event that is not JSON")
		}
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			return voice.ChatResult{}, fmt.Errorf("the language model failed: %.*s", errorDetailBytes, chunk.Error)
		}
		if chunk.Usage != nil {
			result.ReasoningTokens = chunk.Usage.CompletionTokensDetails.ReasoningTokens
		}
		for _, choice := range chunk.Choices {
			if reasoning := choice.Delta.ReasoningContent + choice.Delta.Reasoning; reasoning != "" {
				delta(voice.ChatDelta{Reasoning: reasoning})
			}
			if choice.Delta.Content != "" {
				delta(voice.ChatDelta{Text: choice.Delta.Content})
			}
			for _, part := range choice.Delta.ToolCalls {
				call := calls[part.Index]
				if call == nil {
					call = &voice.ToolCall{Type: "function"}
					calls[part.Index] = call
				}
				if part.ID != "" {
					call.ID = part.ID
				}
				call.Function.Name += part.Function.Name
				call.Function.Arguments += part.Function.Arguments
			}
			if choice.FinishReason != "" {
				result.FinishReason = choice.FinishReason
			}
		}
	}
	if err := events.Err(); err != nil {
		return voice.ChatResult{}, fmt.Errorf("the language model's reply was cut off: %w", err)
	}
	indexes := make([]int, 0, len(calls))
	for index := range calls {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for position, index := range indexes {
		call := *calls[index]
		if call.ID == "" {
			call.ID = fmt.Sprintf("call_%d", position)
		}
		if call.Function.Arguments == "" {
			call.Function.Arguments = "{}"
		}
		result.ToolCalls = append(result.ToolCalls, call)
	}
	return result, nil
}
