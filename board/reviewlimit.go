package board

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/andycop/agent-framework/store"
)

// A verdict the reviewer gave earlier in the session, shown to it at its
// next review so it does not contradict itself unknowingly.
type pastVerdict struct {
	Verdict string // "approved" or "rejected"
	Reason  string
	Auto    bool // recorded by the runner: the reviewer gave no verdict
}

// earlierVerdicts reads the reviewer's verdicts so far, oldest first.
func (s *session) earlierVerdicts(ctx context.Context) ([]pastVerdict, error) {
	// This goal's verdicts only: an earlier goal's do not count against it.
	evs, err := s.db.SessionEventsOfTypes(ctx, s.sess.ID, s.goal.cur.StartSeq, 0, EventGoalRejected, EventGoalApproved)
	if err != nil {
		return nil, err
	}
	var out []pastVerdict
	for _, e := range evs {
		var d struct {
			Reason string `json:"reason"`
			Auto   bool   `json:"auto"`
		}
		json.Unmarshal([]byte(e.DataJSON), &d)
		v := pastVerdict{Verdict: "rejected", Reason: d.Reason, Auto: d.Auto}
		if e.Type == EventGoalApproved {
			v.Verdict = "approved"
		}
		out = append(out, v)
	}
	return out, nil
}

// earlierVerdictsText lists the reviewer's earlier verdicts for its next
// review; "" when there are none.
func earlierVerdictsText(vs []pastVerdict) string {
	if len(vs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nYOUR EARLIER VERDICTS IN THIS SESSION (oldest first). The planner has answered them since. " +
		"You may change your mind, but say why; do not contradict a fact you checked before (that a file exists, what it says) " +
		"without checking it again with the file tools:\n")
	for i, v := range vs {
		reason := clipText(v.Reason, 600)
		if v.Auto {
			reason = "(no verdict given: " + reason + ")"
		}
		fmt.Fprintf(&b, "%d. %s: %s\n", i+1, v.Verdict, reason)
	}
	return b.String()
}

// rejectionsAllowed is the reviewer rejections allowed so far: the limit,
// plus one for each time the person chose one more round.
func (s *session) rejectionsAllowed(ctx context.Context) (int, error) {
	ds, err := s.db.SessionDecisions(ctx, s.sess.ID)
	if err != nil {
		return 0, err
	}
	n := s.cfg.Limits.MaxRejections
	for _, d := range ds {
		if s.goal.followOn() && d.CreatedAt.Before(s.goal.cur.StartedAt) {
			continue // an earlier goal's
		}
		if d.Kind == KindReviewLimit && d.Status == store.DecisionAnswered && d.Answer == OptionOneMoreRound {
			n++
		}
	}
	return n, nil
}

// reviewLimit acts after a rejection: below the limit it does nothing
// (done is false). At the limit the session ends as not_approved, or,
// when questions hold for the person, a review_limit decision is put to
// them (done, and the loop parks until they answer). stop says the
// session should stop.
func (s *session) reviewLimit(ctx context.Context, summary, why string) (done, stop bool) {
	past, err := s.earlierVerdicts(ctx)
	if err == nil {
		var allowed int
		if allowed, err = s.rejectionsAllowed(ctx); err == nil {
			rejected := 0
			for _, v := range past {
				if v.Verdict == "rejected" {
					rejected++
				}
			}
			if rejected < allowed {
				return false, false
			}
			return true, s.atReviewLimit(ctx, summary, why, rejected)
		}
	}
	if ctx.Err() == nil {
		s.fail(fmt.Errorf("count the reviewer's rejections: %w", err))
	}
	return true, true
}

func (s *session) atReviewLimit(ctx context.Context, summary, why string, rejected int) bool {
	if !s.cfg.Escalation.Hold() {
		s.end(OutcomeNotApproved, fmt.Sprintf("the reviewer rejected the planner's answer %d times (limits.max_rejections); last reason: %s",
			rejected, clipText(why, 300)))
		return true
	}
	q := fmt.Sprintf("The reviewer has rejected the planner's answer %d times, the limit for this session. Its last reason: %s "+
		"Accept the planner's last answer as it is, end the session as not approved, or let the planner try once more?",
		rejected, clipText(why, 600))
	d, err := s.db.AskDecision(ctx, store.Decision{SessionID: s.sess.ID, Kind: KindReviewLimit, Question: q,
		Options: []string{OptionAcceptAnswer, OptionEndNotApproved, OptionOneMoreRound}, Default: OptionEndNotApproved,
		Context: clipText("The planner's answer: "+summary, store.MaxDecisionContext-10), WaitUntil: s.board.waitUntil()},
		RolePlanner, store.Actor{Agent: RunnerAgent})
	if err != nil {
		if ctx.Err() == nil {
			s.fail(fmt.Errorf("ask about the review limit: %w", err))
		}
		return true
	}
	s.reviewAnswer = summary
	s.logf("decision %s: the reviewer's rejections reached the limit; the person decides", d.ID)
	return false
}

// reviewLimitAnswered acts on the person's answer to a review_limit
// decision (or its default). It returns true when the session should stop.
func (s *session) reviewLimitAnswered(ctx context.Context, d store.Decision, how string) bool {
	switch d.Answer {
	case OptionAcceptAnswer:
		s.answer = s.reviewAnswer
		if s.answer == "" { // a resumed runner: the answer kept with the question
			s.answer = strings.TrimPrefix(d.Context, "The planner's answer: ")
		}
		// Recorded as the approval of the last proposal, by the person, so
		// the session's final answer reads from its events (FinalAnswer).
		s.event("", RunnerAgent, EventGoalApproved, map[string]any{"reason": fmt.Sprintf("accepted by %s at the review limit (decision %s)", d.AnsweredBy, d.ID),
			"by": d.AnsweredBy, "decision": d.ID})
		s.end(OutcomeGoalMet, fmt.Sprintf("the reviewer rejected the planner's answer, and %s accepted it (decision %s)", d.AnsweredBy, d.ID))
		return true
	case OptionOneMoreRound:
		return s.wakePlanner(ctx, because(answerCause(d), fmt.Sprintf("the reviewer rejected your answer up to the session's limit, and the person allowed one more round (decision %s%s)",
			d.ID, noteText(d.Note)), d.ID))
	}
	s.end(OutcomeNotApproved, fmt.Sprintf("the reviewer rejected the planner's answer up to the limit, and the session ended without an approved answer (decision %s: %s)", d.ID, how))
	return true
}
