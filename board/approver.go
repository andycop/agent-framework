package board

import (
	"context"
	"fmt"
	"time"

	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/store"
)

// gateApprover is the approval gate's approver for board runs
// (capability.Approver; docs/foundations.md, S2). Every tool call of every
// class reaches it with the gate's proposal. It returns an allow or a
// refusal at once, unchanged; only a call the gate would ask about is
// carried to the person, as a decision needed of kind gate_ask, and the
// call is held until the person allows or refuses it, its waiting limit
// passes (then it is refused: the default), or the run's context ends (a
// stop or the run's time limit: refused, and the question is cancelled).
//
// It never lifts a refusal (the gate does not let it) and makes no tool
// newly allowed: today every registered tool is allowed or refused before
// asking, so nothing reaches the person (TestNoRegisteredToolReachesThePerson).
// When the brief does not send gate asks back to the person, an ask is
// refused as capability.NoApprover refuses it.
type gateApprover struct {
	s *session
	a *Agent
}

func (g *gateApprover) Approve(ctx context.Context, req capability.Request, proposed capability.Decision) capability.Decision {
	if proposed.Verdict != capability.Ask {
		return proposed
	}
	if !g.s.cfg.Escalation.Has(EscGateAsk) {
		return capability.NoApprover{}.Approve(ctx, req, proposed)
	}
	return g.s.holdForPerson(ctx, g.a, req)
}

func refusal(why string) capability.Decision {
	return capability.Decision{Verdict: capability.Refuse, Reason: why, Asked: true}
}

// holdForPerson posts a gate_ask decision for one tool call and waits for
// its answer.
func (s *session) holdForPerson(ctx context.Context, a *Agent, req capability.Request) capability.Decision {
	bctx := context.WithoutCancel(ctx) // the records are written even when the run is ending
	target := "no named target"
	if req.Target != nil {
		target = req.Target.String()
	}
	q := fmt.Sprintf("%s (run %s) wants to call the tool %q (class %s, %s) on %s. Allow this one call?",
		a.Name, a.RunID, req.Tool.Name, req.Tool.Class, req.Tool.Provenance, target)
	d, err := s.db.AskDecision(bctx, store.Decision{SessionID: s.sess.ID, Kind: KindGateAsk, Question: q,
		Options: []string{OptionRefuse, OptionAllow}, Default: OptionRefuse,
		Context:   "call input: " + clipText(string(req.Input), 1000),
		WaitUntil: s.board.waitUntil()}, "", a.actor())
	if err != nil {
		return refusal("this call needs a person's approval, and the question could not be put to them: " + err.Error())
	}
	// Waiting for the person is not the run's working time, and a call
	// held for the person does not keep the session from parking.
	if ri := runFrom(ctx); ri != nil {
		ri.clock.Pause()
		defer ri.clock.Resume()
	}
	s.holdStarted()
	defer s.holdEnded()
	t := time.NewTicker(s.poll)
	defer t.Stop()
	for {
		cur, err := s.db.GetDecision(bctx, s.sess.ID, d.ID)
		if err == nil {
			switch cur.Status {
			case store.DecisionAnswered:
				if cur.Answer == OptionAllow {
					// The note reaches the agent with its next board tool
					// result (the allowed tool's own result is the tool's).
					if cur.Note != "" {
						a.notify(fmt.Sprintf("%s allowed your call to %s (decision %s)%s", cur.AnsweredBy, req.Tool.Name, cur.ID, noteText(cur.Note)))
					}
					return capability.Decision{Verdict: capability.Allow, Asked: true}
				}
				return refusal(fmt.Sprintf("%s refused this call (decision %s)%s", cur.AnsweredBy, cur.ID, noteText(cur.Note)))
			case store.DecisionDefaulted:
				return refusal(fmt.Sprintf("nobody answered decision %s in time, so the call is refused (the default)", cur.ID))
			case store.DecisionCancelled:
				return refusal(fmt.Sprintf("decision %s was cancelled: %s", cur.ID, cur.Note))
			}
			if !cur.Held() && !time.Now().Before(cur.WaitUntil) {
				if _, err := s.db.DefaultDecision(bctx, s.sess.ID, cur.ID, time.Now(), store.Actor{Agent: RunnerAgent}); err == nil {
					continue // read it back: defaulted
				}
				// Answered or ended meanwhile, or a failed write: read it
				// again at the next tick.
			}
		}
		select {
		case <-ctx.Done():
			s.db.CancelDecision(bctx, s.sess.ID, d.ID, "the run ended while the call waited for an answer", store.Actor{Agent: RunnerAgent})
			return refusal(fmt.Sprintf("the run ended while the call waited for decision %s", d.ID))
		case <-t.C:
		}
	}
}
