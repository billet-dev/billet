package guestcheckout

import (
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
)

// AN OWNER'S START OF THE CODING AGENT (#1462). The workspace's owner, or a collaborator the
// owner shared it with, asks the agent started again on its conversation (RequestStartAgent),
// or a running one's session ended and started again (RequestRestartAgent). The guest admits
// or refuses it at once, from a closed set, and carries an admitted start out after its answer:
// a start takes up to AgentStartBound, longer than a person's request may wait. What became of
// it is read from the agent's state, under the Request the answer names.
//
// ONE START OF THE AGENT AT A TIME, an owner's or a refused removal's (resume-agent): a second
// owner's start is refused while one is under way, and a refused removal's waits for it, so
// neither's ticket is ever the one the other's reload acts on.

// Starter is what an owner's start acts on: the guest's agent, or a test's.
type Starter interface {
	// Admit judges an owner's start, as ask says it, within ctx: a refusal's reason from the
	// closed set, or the start to carry out and the identity it is recorded under. Admit is asked
	// holding the one start at a time, and the start runs holding it.
	Admit(ctx context.Context, ask StartAsk) Admission
}

// StartAsk is what an owner asked of the agent: a start, a restart (one that may still run, its
// session ended first), or a task its conversation is asked next (#1623), which a task's
// Interrupt alone lets end an agent that says it is working. Conversation, where a start or a
// restart names one, is a new conversation the agent begins on (#1526), the id the control plane
// chose and recorded, and every later start of the agent goes on with.
type StartAsk struct {
	Restart      bool
	Task         *Task
	Conversation string
}

// Admission is an owner's start admitted or refused: Why, one of the unsettled reasons, refuses
// it; otherwise Start carries it out under Request once its answer has been written, and Abandon,
// when set, records that it never will be, its answer never having reached its asker.
type Admission struct {
	Request string
	Start   func(ctx context.Context) error
	Abandon func()
	Why     string
}

// startRequestRe is a start's identity: 32 lower-case hexadecimal digits.
var startRequestRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// conversationRe is a conversation's id as the control plane names one: a UUID in lower case.
var conversationRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// StartRequest is the line an owner's start of the agent is asked by: RequestStartAgent, or
// RequestRestartAgent where restart, followed, where conversation names one, by the new
// conversation the agent begins on (#1526). A conversation that is not a lower-case UUID is refused.
func StartRequest(restart bool, conversation string) (string, error) {
	request := RequestStartAgent
	if restart {
		request = RequestRestartAgent
	}

	switch {
	case conversation == "":
		return request, nil
	case !conversationRe.MatchString(conversation):
		return "", errors.New("guestcheckout: a new conversation is named by its id, a lower-case UUID")
	}

	return request + " " + conversation, nil
}

// parseStartLine reads line as an owner's start that names a new conversation (#1526): the
// start's or the restart's word, one space, and a lower-case UUID, nothing else.
func parseStartLine(line string) (StartAsk, bool) {
	word, conversation, ok := strings.Cut(line, " ")
	if !ok || (word != RequestStartAgent && word != RequestRestartAgent) || !conversationRe.MatchString(conversation) {
		return StartAsk{}, false
	}

	return StartAsk{Restart: word == RequestRestartAgent, Conversation: conversation}, true
}

// IsStartRequest says s is a start's identity as an Accepted answer names one.
func IsStartRequest(s string) bool { return startRequestRe.MatchString(s) }

// slot is the server's one start of the agent at a time.
func (s *Server) slot() chan struct{} {
	s.startsOnce.Do(func() { s.starts = make(chan struct{}, 1) })

	return s.starts
}

// takeSlot holds the one start of the agent at a time, waited for within ctx, and answers its
// release.
func (s *Server) takeSlot(ctx context.Context) (func(), error) {
	slot := s.slot()

	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// startAgent judges an owner's start: refused at once while another start holds the slot, or as
// its Starter judges; admitted, answered Accepted, and then, by what it answers, carried out
// holding the slot, within AgentStartBound and the service's own life, never the connection's,
// which ends with the answer. The caller writes the answer first, and launches the start only once
// it was written: a start whose asker never heard it accepted is abandoned, never carried out.
func (s *Server) startAgent(ctx context.Context, ask StartAsk) (Report, func(answered bool)) {
	if s.Starter == nil {
		return unsettled(WhyNoAgent), nil
	}

	slot := s.slot()

	select {
	case slot <- struct{}{}:
	default:
		return unsettled(WhyStarting), nil
	}

	admitCtx, cancel := context.WithTimeout(ctx, AnswerBound-requestBound)
	a := s.Starter.Admit(admitCtx, ask)

	cancel()

	if a.Why != "" || a.Start == nil || !IsStartRequest(a.Request) {
		<-slot

		// A REFUSAL OUTSIDE THE SET, or an admission without a start, is could-not-tell.
		if !unsettledWhys[a.Why] {
			return unsettled(WhyAgent), nil
		}

		return unsettled(a.Why), nil
	}

	// HELD FROM THE ADMISSION TO THE START'S END, its answer's write among it, so no other start
	// comes between; AND TRACKED FROM ITS ADMISSION, before its answer is written, so whoever has
	// heard it accepted and waits for the server's starts waits for it.
	s.started.Add(1)

	return Report{State: Accepted, Request: a.Request}, func(answered bool) {
		if !answered {
			defer s.started.Done()

			if a.Abandon != nil {
				a.Abandon()
			}

			<-slot

			return
		}

		go func() {
			defer s.started.Done()
			defer func() { <-slot }()

			startCtx, cancel := context.WithTimeout(ctx, AgentStartBound)
			defer cancel()

			if err := a.Start(startCtx); err != nil {
				s.logf("an owner's start of the coding agent did not start it", err)
			}
		}()
	}
}

// carryStart answers an owner's start, restart or task as ask says it, and launches an admitted one
// once its answer is written. CARRIED OUT ONLY ONCE ITS ACCEPTANCE IS WRITTEN: a start whose asker
// never heard it is abandoned (#1462). AND NEVER BESIDE A SUSPENSION'S BARRIER (#514), which ends
// the agent and starts it on its own way back: refused while the barrier holds the guest.
func (s *Server) carryStart(ctx context.Context, stream io.Writer, d deadliner, ask StartAsk) error {
	var launch func(answered bool)

	rep := s.outsideBarrier(func() Report {
		r, l := s.startAgent(ctx, ask)
		launch = l

		return r
	})
	err := s.write(stream, d, rep)

	if launch != nil {
		launch(err == nil)
	}

	return err
}

// WaitStarts returns once every owner's start the server admitted has ended.
func (s *Server) WaitStarts() { s.started.Wait() }
