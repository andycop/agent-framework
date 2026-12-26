package jobstore

import (
	"context"
	"reflect"
	"strings"
	"time"

	"github.com/andycop/agent-framework/store"
)

// refusalTime is how long keeping a refusal may take. It is not cut short by
// the end of the channel.
const refusalTime = 5 * time.Second

// refused keeps a refused request in the database (store.Refusal), before
// the job has its answer. The job is not told of it.
func (s *Server) refused(ctx context.Context, scope *Scope, q request, text string, log *lines) {
	ctx, cancel := context.WithTimeout(store.Unmetered(context.WithoutCancel(ctx)), refusalTime)
	defer cancel()
	method := clip(q.Method, 60)
	r := store.Refusal{At: time.Now(), Kind: store.RefusalJob, Job: scope.job, JobKind: scope.kind.String(), SessionID: scope.session,
		Method: method, Reason: strings.TrimPrefix(strings.TrimPrefix(text, method+": "), ErrRefused.Error()+": ")}
	scope.mu.Lock()
	r.Goal = scope.goal
	scope.mu.Unlock()
	if !scope.refusals.Full() {
		r.RunID, r.Agent = s.asker(ctx, scope, q)
	}
	if err := scope.refusals.Add(ctx, s.db, r); err != nil {
		log.add("a refusal could not be recorded: %v", err)
	}
}

// settle writes what is left of a channel's refusals.
func (s *Server) settle(ctx context.Context, scope *Scope) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refusalTime)
	defer cancel()
	scope.refusals.Flush(ctx, s.db)
}

// asker is the run and the agent a request came from, as far as the server
// can tell: what the request itself says, if it names a run of this job and
// an agent of its session. A name that is neither is in the refusal's reason.
func (s *Server) asker(ctx context.Context, scope *Scope, q request) (run, agent string) {
	if scope.kind == KindChat {
		if scope.run != "" {
			agent = chatAgent
		}
		return scope.run, agent
	}
	defer func() { recover() }() // the request is refused already: whatever is wrong with it, it stays unnamed
	var names []string
	if m, ok := methods[q.Method]; ok {
		in, _ := decodeArgs(q, reflect.TypeOf(m.fn))
		for _, v := range in {
			names = append(names, namesIn(v)...)
		}
	}
	c := &call{ctx: ctx, srv: s, db: s.reads, s: scope}
	for _, n := range names {
		switch {
		case n == "":
		case run == "" && scope.runs[n]:
			run = n
		case agent == "" && scope.kind == KindRunner && c.agent(n) == nil:
			agent = n
		}
	}
	if run == "" && len(scope.runs) == 1 && scope.kind != KindRunner {
		for run = range scope.runs {
		}
	}
	if agent == "" && run != "" {
		if r, err := s.reads.FindRun(ctx, run); err == nil {
			agent = r.AgentName
		}
	}
	return run, agent
}

// namesIn are the places of an argument that may name who acts.
func namesIn(v reflect.Value) (out []string) {
	switch v.Kind() {
	case reflect.String:
		return []string{v.String()}
	case reflect.Slice:
		if v.Len() > 0 && v.Index(0).Kind() == reflect.Struct {
			return namesIn(v.Index(0))
		}
	case reflect.Struct:
		fields := []string{"RunID", "Agent", "AgentName"}
		if v.Type() == reflect.TypeFor[store.Run]() {
			fields = append(fields, "ID")
		}
		for _, f := range fields {
			if x := v.FieldByName(f); x.IsValid() && x.Kind() == reflect.String {
				out = append(out, x.String())
			}
		}
	}
	return out
}
