package jobstore

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/store"
)

// What a job says is checked before it is stored: the numbers here, for
// every request alike, and who did it and when in the requests' own checks
// (scope.go). The server later adds these figures up, charges for them and
// waits by these times, so it does not take them on a job's word.
const (
	maxNumber  = 1_000_000_000_000
	maxRatio   = 1000.0
	maxTokens  = 100_000_000 // of one model call
	maxLatency = 24 * time.Hour
	maxCount   = 1_000_000 // rounds, wakes, steps, calls
	maxID      = 200
	maxEvent   = 256 << 10 // bytes of an event's data

	// maxSessionTasks is how many tasks a goal may hold when its session's
	// settings give no limit.
	maxSessionTasks = 1000
	// maxSessionEvents is how many events a session may hold before its
	// runner may add no more: a full session of ten goals has a few
	// thousand.
	maxSessionEvents = 50_000
	// maxBoardBytes is how much one runner may write to its session's board
	// (tasks, findings, reports, events, new runs): as much as one read of
	// the board may load, since more could not be read back.
	maxBoardBytes = maxRead
	// maxJobBytes is how much one job, of any kind, may have the server write
	// in all (Scope.most): the board above, and the runs it records, at any
	// time. It is sixteen times what one request may read: a run of 1000 turns
	// fits, whose every call lists every row, and so does a fork of 24 runs
	// from a long one.
	maxJobBytes = 16 * maxRead
	// leastRecord and leastView are what a record and an entry of a call's
	// view count at least: the database keeps a run's id and more with a
	// record that says nothing.
	leastRecord = 100
	leastView   = 40
	// maxDirections is how many directions one chat message may give one
	// session. A session takes store.MaxDirectionsPerSession in its lifetime.
	maxDirections = 3
	// How many runs one job may make: a runner one for every wake, task and
	// review of a goal, any other job at most the runs of a fork. And how
	// many groups and context edits a fork may record.
	maxSessionRuns = 3000
	maxJobRuns     = 200
	maxGroups      = 10
	maxEdits       = 100
	// maxEventsRead is the most events one request may ask for (the store's
	// own default).
	maxEventsRead = 10_000
	// maxWait is the longest a question may wait before its default applies.
	maxWait = 30 * 24 * time.Hour
)

var (
	timeType     = reflect.TypeFor[time.Time]()
	durationType = reflect.TypeFor[time.Duration]()
	rowType      = reflect.TypeFor[ledger.Row]()
	decisionType = reflect.TypeFor[store.Decision]()
	blockType    = reflect.TypeFor[llm.ContentBlock]()
)

// sane refuses a text longer than its place allows (sizes.go; most is the
// limit for v itself), a number in v that is negative or absurd, and clears
// every time: the store or the request's check sets them. A ledger row keeps when
// it was written (a fork's rows are copies), and a decision until when it
// waits, which its check looks at.
func sane(v reflect.Value, most size) error {
	switch v.Kind() {
	case reflect.String:
		return most.check(v)
	case reflect.Map:
		b, err := json.Marshal(v.Interface())
		if err != nil {
			return refusef("a value that is not JSON: %v", err)
		}
		if len(b) > maxEvent {
			return refusef("data of %d bytes, at most %d", len(b), maxEvent)
		}
	case reflect.Int, reflect.Int64, reflect.Int32:
		n, limit := v.Int(), int64(maxNumber)
		if v.Type() == durationType {
			limit = int64(maxWait)
		}
		if n < 0 || n > limit {
			return refusef("the number %d", n)
		}
	case reflect.Float64:
		if f := v.Float(); math.IsNaN(f) || f < 0 || f > maxRatio {
			return refusef("the number %g", f)
		}
	case reflect.Pointer:
		if !v.IsNil() {
			return sane(v.Elem(), most)
		}
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return nil
		}
		for i := range v.Len() {
			if err := sane(v.Index(i), most); err != nil {
				return err
			}
		}
	case reflect.Struct:
		if v.Type() == timeType {
			v.SetZero()
			return nil
		}
		if v.Type() == blockType {
			return nil // a row's content: as large as a request may be
		}
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if !f.IsExported() || f.Type == timeType && (v.Type() == rowType || v.Type() == decisionType && f.Name == "WaitUntil") {
				continue
			}
			if err := sane(v.Field(i), fieldSize(v.Type(), f.Name)); err != nil {
				return fmt.Errorf("%w (%s)", err, f.Name)
			}
		}
	}
	return nil
}

// upTo refuses a number above most.
func upTo(what string, n, most int) error {
	if n < 0 || n > most {
		return refusef("%s of %d, at most %d", what, n, most)
	}
	return nil
}

// newID checks an id a job chose.
func newID(what, id string) error {
	if strings.TrimSpace(id) == "" {
		return refusef("a %s needs an id", what)
	}
	if len(id) > maxID {
		return refusef("a %s id of %d bytes, at most %d", what, len(id), maxID)
	}
	return nil
}

func tokens(ns ...*int) error {
	for _, n := range ns {
		if n != nil {
			if err := upTo("a token count", *n, maxTokens); err != nil {
				return err
			}
		}
	}
	return nil
}

// began is when a call that has just ended was started.
func began(latency time.Duration) (time.Time, error) {
	if latency > maxLatency {
		return time.Time{}, refusef("a call that took %s", latency)
	}
	return time.Now().Add(-latency), nil
}

// sessionLimits is what a session's stored settings (board.Config) say that
// the server holds its runner to.
type sessionLimits struct {
	Workers int `json:"workers"`
	Limits  struct {
		MaxTasks int `json:"max_tasks"`
	} `json:"limits"`
	Escalation struct {
		Unanswered   string          `json:"unanswered"`
		DecisionWait json.RawMessage `json:"decision_wait"` // board.Duration: text, or nanoseconds
	} `json:"escalation"`
}

func (c *call) limits() (sessionLimits, error) {
	var l sessionLimits
	sess, err := c.db.GetSession(c.ctx, c.s.session)
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal([]byte(sess.ConfigJSON), &l); err != nil {
		return l, fmt.Errorf("the session's settings: %w", err)
	}
	return l, nil
}

// tasksArg replaces the limit on tasks a job gives (argument i) with the
// session's own, unless the job's is lower.
func (c *call) tasksArg(i int) error {
	l, err := c.limits()
	if err != nil {
		return err
	}
	most := l.Limits.MaxTasks
	if most <= 0 || most > maxSessionTasks {
		most = maxSessionTasks
	}
	if n := c.args(i).(int); n > 0 && n < most {
		most = n
	}
	c.set(i, most)
	return nil
}

// waitUntil is until when a question asked now waits: as the session's
// settings say, and never so short a time that nobody could answer.
func (c *call) waitUntil(asked time.Time) (time.Time, error) {
	if asked.IsZero() {
		return asked, nil // held for the person
	}
	l, err := c.limits()
	if err != nil {
		return asked, err
	}
	if l.Escalation.Unanswered == "hold" { // board.UnansweredHold
		return time.Time{}, nil
	}
	now := time.Now()
	var d time.Duration
	var text string
	if json.Unmarshal(l.Escalation.DecisionWait, &text) == nil {
		d, _ = time.ParseDuration(text)
	} else {
		json.Unmarshal(l.Escalation.DecisionWait, &d)
	}
	if d > 0 && d <= maxWait {
		return now.Add(d), nil
	}
	if asked.Before(now) || asked.After(now.Add(maxWait)) {
		return asked, refusef("a question that waits until %s", asked.Format(time.RFC3339))
	}
	return asked, nil
}
