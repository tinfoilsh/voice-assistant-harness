package voice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// gateWait is how long a reply is held for the gate's verdict.
	gateWait = 500 * time.Millisecond

	gateHeader   = "A voice assistant named %s is listening to people in a room. Transcript, oldest first:"
	gateSpeaker  = "%s (assistant): %s"
	gateLatest   = ">>> "
	gateQuestion = "Should the voice assistant %[1]s speak now, in reply to the latest lines (marked >>>)? " +
		"%[1]s speaks only when the latest line is addressed to it: by name, as a follow-up to its own previous " +
		"answer, or as a question or request that is meant for an assistant rather than for a person in the room. " +
		"%[1]s stays silent when people talk to each other (also when they ask each other questions), when a line " +
		"is addressed to another person, and when they talk about %[1]s rather than to it. " +
		"The lines come from speech recognition: words can be wrong, a sentence can be split over several " +
		"lines, and the name %[1]s is often misspelled."
	// roomInstructions follow a session's instructions while its gate is on.
	// Without a diarizer they say so with roomUnlabeled.
	roomInstructions = "Your name is %s. Several people are talking near you. The user messages hold everything they " +
		"said, one line for each turn%s, and many lines were said to each other " +
		"and not to you. The latest line is meant for you: answer it, and use the earlier lines as context only."
	roomUnlabeled = ", without telling the speakers apart"

	// unansweredSeparator keeps each turn of a gated session on its own line.
	unansweredSeparator = "\n"

	passedNotAddressed = "not meant for the assistant"
	passedNextTurn     = "the next turn came before a verdict"
	passedLate         = "no verdict in time"
	passedFailed       = "no verdict: "
	spokeNamed         = "the assistant was named; "
)

// gateInput is the conversation as the gate reads it: the last context lines
// that were said, without their speakers, then the turn to judge.
func gateInput(name string, context int, history []Message, latest string) string {
	var lines []string
	for _, message := range history {
		content := deref(message.Content)
		switch {
		case content == "":
		case message.Role == "user":
			for _, line := range strings.Split(content, unansweredSeparator) {
				lines = append(lines, speakerPrefix.ReplaceAllString(line, ""))
			}
		case message.Role == "assistant":
			lines = append(lines, fmt.Sprintf(gateSpeaker, name, content))
		}
	}
	lines = lines[max(0, len(lines)-context):]
	return strings.Join(append(append([]string{fmt.Sprintf(gateHeader, name)}, lines...), gateLatest+latest), "\n")
}

// admitted waits for the gate's verdict and reports whether the reply may be
// heard.
func (r *reply) admitted() bool {
	select {
	case <-r.decided:
		return r.speak
	case <-r.ctx.Done():
		return false
	}
}

// gate asks whether a reply's turn was meant for the assistant, and then
// lets the reply be heard or ends it unseen. Without a verdict the assistant
// speaks only if the turn names it.
func (s *Session) gate(r *reply, input, latest string) {
	ctx, cancel := context.WithTimeout(r.ctx, gateWait)
	probability, err := s.up.Decide(ctx, DecisionRequest{
		Model: r.config.GateModel, Input: input, Question: fmt.Sprintf(gateQuestion, r.config.Name),
	})
	cancel()
	if !s.lockFlow(r.ctx) {
		return
	}
	defer s.unlockFlow()
	s.mu.Lock()
	running := r.status == statusRunning
	r.markLocked("gate_done")
	s.mu.Unlock()
	if !running {
		return
	}
	if err != nil {
		reason := passedFailed + err.Error()
		if errors.Is(err, context.DeadlineExceeded) {
			reason = passedLate
		}
		if !strings.Contains(strings.ToLower(latest), strings.ToLower(r.config.Name)) {
			s.passLocked(r, reason, nil)
			return
		}
		r.reason = spokeNamed + reason
	} else {
		r.probability = &probability
		if probability < r.config.GateThreshold {
			s.passLocked(r, passedNotAddressed, r.probability)
			return
		}
	}
	r.speak = true
	s.announce(r)
	close(r.decided)
}

// passLocked ends a reply nothing of which was shown. Its turn stays in the
// conversation, as speech the assistant heard and did not answer.
func (s *Session) passLocked(r *reply, reason string, probability *float64) {
	s.mu.Lock()
	r.status = statusPassed
	s.mu.Unlock()
	r.cancel()
	close(r.decided)
	<-r.finished
	s.emit(ServerEvent{Type: ServerTurnPassed, Turn: r.turn, Reason: reason, Probability: probability})
}
