package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/adapter"
)

// runInfo is what the board's tools and approver need to know about the
// agent run they serve: its time-limit clock (paused while a call is held
// for the person) and its agent (for notes delivered with the next board
// tool result). It travels in the run's context.
type runInfo struct {
	clock *budget
	agent *Agent

	mu  sync.Mutex
	cut map[string]bool // tool call ids cut off at the output limit
	win windowState     // the run's context, as its calls report it (window.go)
}

func (ri *runInfo) markCut(id string) {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	if ri.cut == nil {
		ri.cut = map[string]bool{}
	}
	ri.cut[id] = true
}

// wasCut reports whether the tool call id was cut off at the output limit.
func (ri *runInfo) wasCut(id string) bool {
	if ri == nil || id == "" {
		return false
	}
	ri.mu.Lock()
	defer ri.mu.Unlock()
	return ri.cut[id]
}

// cutWatch wraps a run's model provider to notice a tool call cut off at
// the output limit. Norma hands such a call to its tool with the input
// "{}" (its JSON was incomplete), so the tool alone cannot tell it from a
// call with no input; the watch marks the call's id first, and the board
// tool answers it with CutOffMessage. A call is cut off when its input is
// not valid JSON once the block ends, or is empty and the reply stopped at
// the output limit right after it.
type cutWatch struct {
	llm.Provider
	ri *runInfo
}

func lengthStop(r string) bool { return r == "max_tokens" || r == "length" }

func (w cutWatch) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		var id string
		var in strings.Builder
		building := false
		end := func(stop string) {
			if !building {
				return
			}
			building = false
			raw := strings.TrimSpace(in.String())
			if (raw != "" && !json.Valid([]byte(raw))) || (raw == "" && lengthStop(stop)) {
				w.ri.markCut(id)
			}
		}
		sent := estimateRequest(req)
		if err := w.ri.fits(sent); err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		w.ri.callStarted(sent)
		var usage llm.Usage
		failed, ended := false, false
		// The usage is taken at message_stop, before the event is passed
		// on: the consumer may stop reading there.
		finish := func() {
			if !failed && !ended {
				ended = true
				w.ri.callEnded(sent, usage)
			}
		}
		for ev, err := range w.Provider.Stream(ctx, req) {
			if err != nil {
				failed = true
			} else {
				usage.MergeEcho(ev.Usage)
				if ev.Type == llm.SEMessageStop {
					finish()
				}
			}
			if err == nil {
				switch ev.Type {
				case llm.SEToolInputJSON:
					if building {
						in.WriteString(ev.Text)
					}
				case llm.SEToolUseSignature:
				default:
					end(ev.StopReason)
					if ev.Type == llm.SEToolUseStart {
						id, building = ev.ToolID, true
						in.Reset()
					}
				}
			}
			if !yield(ev, err) {
				return
			}
		}
		end("")
		finish()
	}
}

func (w cutWatch) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	sent := estimateRequest(req)
	if err := w.ri.fits(sent); err != nil {
		return llm.Message{}, "", llm.Usage{}, err
	}
	w.ri.callStarted(sent)
	m, stop, u, err := w.Provider.Complete(ctx, req)
	if err == nil {
		w.ri.callEnded(sent, u)
	}
	if err == nil && lengthStop(stop) {
		for i := len(m.Content) - 1; i >= 0; i-- {
			if b := m.Content[i]; b.Type == llm.BlockToolUse {
				if raw := strings.TrimSpace(string(b.Input)); raw == "" || raw == "{}" || !json.Valid([]byte(raw)) {
					w.ri.markCut(b.ID)
				}
				break
			}
		}
	}
	return m, stop, u, err
}

type runKey struct{}

func withRun(ctx context.Context, ri *runInfo) context.Context {
	return context.WithValue(ctx, runKey{}, ri)
}

func runFrom(ctx context.Context) *runInfo {
	ri, _ := ctx.Value(runKey{}).(*runInfo)
	return ri
}

// limitText is a time limit as people read it: "10-minute" for whole
// minutes, otherwise the duration ("90s").
func limitText(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%d-minute", int(d/time.Minute))
	}
	return d.String()
}

// explainEnd replaces the error of a run that was stopped from outside its
// loop (a context error such as "context canceled" or "context deadline
// exceeded") with what stopped it, in words a person reads: for example
// "stopped: the run reached its 10-minute limit". parent is the context
// the run was started under; rctx is the run's own, which the run's time
// limit cancels; allowed is its share of model calls (0: none).
func (s *session) explainEnd(parent, rctx context.Context, res adapter.Result, limit time.Duration, allowed int) adapter.Result {
	if rctx.Err() == nil && !errors.Is(res.Err, context.DeadlineExceeded) && !errors.Is(res.Err, context.Canceled) {
		return res
	}
	why := ""
	cause := context.Cause(rctx)
	var sr *stopRequest
	switch {
	case errors.Is(cause, errRunTime):
		why = fmt.Sprintf("stopped: the run reached its %s limit (max_duration; time waiting for a turn to call the model is not counted)", limitText(limit))
		res.Reason = harness.ReasonTimeout
	case errors.As(cause, &sr):
		why = "stopped: " + sr.by + " asked the session to stop"
	case errors.Is(cause, errWallTime):
		why = fmt.Sprintf("stopped: the session reached its %s limit (max_wall_time)", limitText(time.Duration(s.cfg.Limits.MaxWallTime)))
	case errors.Is(cause, errModelCalls):
		why = fmt.Sprintf("stopped: the session reached its limit of %d work calls (max_model_calls: workers and reviewer)", s.cfg.Limits.MaxModelCalls)
	case errors.Is(cause, errTaskCalls):
		why = fmt.Sprintf("stopped: the run used the %d model calls its task was given", allowed)
		res.Reason = harness.ReasonMaxTurns
	case errors.Is(cause, errPlannerCalls):
		why = "stopped: " + plannerCallsText(s.cfg)
	case errors.Is(cause, errClosingCalls):
		why = fmt.Sprintf("stopped: the closing turn reached its limit of %d model calls", s.cfg.Limits.Closing())
	case errors.Is(cause, errEndedElsewhere):
		why = "stopped: the session was ended elsewhere"
	case parent.Err() != nil && errors.Is(context.Cause(parent), context.Canceled):
		why = "stopped: its task was dropped or replaced, or the session is ending"
	case errors.Is(res.Err, context.DeadlineExceeded):
		why = fmt.Sprintf("stopped: the run reached the longest any run may last (%s)", adapter.HoldCeiling)
	default:
		return res
	}
	res.Err = errors.New(why)
	return res
}
