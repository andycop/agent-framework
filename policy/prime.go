package policy

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/andycop/agent-framework/ledger"
)

// RecordedStep is one model request's decisions as a run recorded them.
type RecordedStep struct {
	Step      int
	Decisions []Decision
}

// Recorded is what a fork knows about its parent's policy, for Prime.
type Recorded struct {
	// Policy is the parent's recorded policy name. Prime refuses a policy
	// whose Name differs: a fork that varies the policy starts cold.
	Policy string
	// Budget is the parent's budget. The fork step's decisions are replayed
	// only when the fork's first request has exactly this budget.
	Budget Budget
	// ForkStep is the parent's call number that the fork replaces.
	ForkStep int
	// Steps are the parent's recorded decisions for its steps 1..ForkStep,
	// with the PARENT's row ids. The entry for ForkStep is required, even
	// when it has no decisions (the parent sent everything full). Later
	// steps are ignored. Prime maps ids through the fork rows' Origin.
	Steps []RecordedStep
}

// Primer is implemented by policies that carry state from one request to the
// next (summarise, curate). A fork that keeps the parent's policy calls Prime
// once, before its first model call, so the policy continues where the
// parent's was instead of starting cold. Stateless policies need no priming:
// given the same rows and budget they decide as the parent did.
type Primer interface {
	// Prime readies the policy for a fork. rows are the fork's own rows as
	// recorded in its ledger before its first call (its seed, each with
	// Origin set to the parent's row id). After a successful Prime, Decide
	// for a request whose rows are exactly rows and whose budget is
	// rec.Budget returns the parent's decisions at rec.ForkStep, mapped to
	// the fork's row ids, without any Aux call; later requests continue from
	// the primed state. On error the policy is unchanged and the caller
	// should run it cold and say so.
	Prime(rows []ledger.Row, rec Recorded) error
}

// anchorPrefix starts the text of the row that carries a turn's summary.
const anchorPrefix = "Summary of this turn's messages and tool results: "

// PinReporter is implemented by policies that implement Primer. PinReport
// says whether the decisions pinned by the last Prime were returned at the
// first Decide after it, and if not, why. Before that Decide it reports
// false with "no request decided since Prime"; without a Prime, false with
// "not primed".
type PinReporter interface {
	PinReport() (used bool, why string)
}

// pins holds decisions replayed verbatim for one exact request.
type pins struct {
	mu   sync.Mutex
	list []pin
	// The outcome of the first lookup after the last add.
	primed, decided, used bool
	why                   string
}

func (p *pins) report() (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case !p.primed:
		return false, "not primed"
	case !p.decided:
		return false, "no request decided since Prime"
	}
	return p.used, p.why
}

// PinReport implements PinReporter.
func (s *Summarise) PinReport() (bool, string) { return s.pins.report() }

// PinReport implements PinReporter.
func (c *Curate) PinReport() (bool, string) { return c.pins.report() }

type pin struct {
	cover  int
	prefix string
	budget Budget
	ds     []Decision
}

func (p *pins) add(rows []ledger.Row, b Budget, ds []Decision) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.list = append(p.list, pin{cover: len(rows), prefix: prefixDigest(rows), budget: b, ds: ds})
	p.primed, p.decided, p.used, p.why = true, false, false, ""
}

// lookup returns the pinned decisions for exactly these rows and budget.
func (p *pins) lookup(rows []ledger.Row, b Budget) ([]Decision, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.list) == 0 {
		return nil, false
	}
	first := !p.decided
	p.decided = true
	digest := ""
	why := ""
	for _, pn := range p.list {
		switch {
		case pn.cover != len(rows):
			why = fmt.Sprintf("rows differ from the parent's at the fork step (%d rows, the parent had %d)", len(rows), pn.cover)
			continue
		case pn.budget != b:
			why = fmt.Sprintf("budget differs from the parent's (%+v, the parent had %+v)", b, pn.budget)
			continue
		}
		if digest == "" {
			digest = prefixDigest(rows)
		}
		if pn.prefix == digest {
			if first {
				p.used, p.why = true, ""
			}
			return append([]Decision{}, pn.ds...), true
		}
		why = "rows differ from the parent's at the fork step (ids, steps, token counts or kinds)"
	}
	if first {
		p.used, p.why = false, why
	}
	return nil, false
}

// forkMap maps the parent's row ids to the fork's through Origin.
type forkMap map[string]string

func newForkMap(rows []ledger.Row) forkMap {
	m := forkMap{}
	for _, r := range rows {
		if r.Origin != "" {
			m[r.Origin] = r.ID
		}
	}
	return m
}

// exact maps every decision, failing on one whose row the fork lacks.
func (m forkMap) exact(ds []Decision) ([]Decision, error) {
	out := make([]Decision, 0, len(ds))
	for _, d := range ds {
		id, ok := m[d.RowID]
		if !ok {
			return nil, fmt.Errorf("parent decision on row %s has no counterpart in the fork", d.RowID)
		}
		d.RowID = id
		out = append(out, d)
	}
	return out, nil
}

// some maps the decisions it can and drops the rest.
func (m forkMap) some(ds []Decision) []Decision {
	var out []Decision
	for _, d := range ds {
		if id, ok := m[d.RowID]; ok {
			d.RowID = id
			out = append(out, d)
		}
	}
	return out
}

// prepare checks rec against p and rows and returns the fork step's mapped
// decisions, the id map and the recorded steps up to the fork step.
func prepare(p ContextPolicy, rows []ledger.Row, rec Recorded) ([]Decision, forkMap, []RecordedStep, error) {
	if rec.Policy != p.Name() {
		return nil, nil, nil, fmt.Errorf("parent policy %q differs from %q", rec.Policy, p.Name())
	}
	if rec.ForkStep < 1 {
		return nil, nil, nil, fmt.Errorf("fork step %d", rec.ForkStep)
	}
	for _, r := range rows {
		if r.Step >= rec.ForkStep {
			return nil, nil, nil, fmt.Errorf("fork row %s is of step %d, not before the fork step %d", r.ID, r.Step, rec.ForkStep)
		}
	}
	m := newForkMap(rows)
	var steps []RecordedStep
	var at *RecordedStep
	for i := range rec.Steps {
		s := rec.Steps[i]
		if s.Step > rec.ForkStep {
			continue
		}
		steps = append(steps, s)
		if s.Step == rec.ForkStep {
			at = &rec.Steps[i]
		}
	}
	if at == nil {
		return nil, nil, nil, fmt.Errorf("no record of the parent's step %d (pass it even when it has no decisions)", rec.ForkStep)
	}
	ds, err := m.exact(at.Decisions)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := Validate(rows, ds); err != nil {
		return nil, nil, nil, fmt.Errorf("parent decisions at step %d: %w", rec.ForkStep, err)
	}
	return ds, m, steps, nil
}

// Prime implements Primer: it pins the parent's fork-step decisions and
// seeds the summary cache with every summary the parent recorded up to the
// fork step, so turns it summarised cost no new Aux call.
func (s *Summarise) Prime(rows []ledger.Row, rec Recorded) error {
	ds, m, steps, err := prepare(s, rows, rec)
	if err != nil {
		return err
	}
	byID := map[string]ledger.Row{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	seeded := map[string]string{}
	for _, st := range steps {
		visible := ledger.VisibleAt(rows, st.Step)
		l := newLayout(visible)
		turns := l.turns()
		for _, d := range m.some(st.Decisions) {
			if d.State != ledger.StateSummary || !strings.HasPrefix(d.Text, anchorPrefix) {
				continue
			}
			row, ok := byID[d.RowID]
			if !ok {
				continue
			}
			for _, t := range turns {
				if t.step != row.Step {
					continue
				}
				system, prompt := s.prompt(l, t)
				seeded[digest(system, prompt)] = strings.TrimPrefix(d.Text, anchorPrefix)
			}
		}
	}
	s.mu.Lock()
	if s.cache == nil {
		s.cache = map[string]string{}
	}
	for k, v := range seeded {
		s.cache[k] = v
	}
	s.mu.Unlock()
	s.pins.add(rows, rec.Budget, ds)
	return nil
}

// verdictStep finds the curator step a reason refers to.
var verdictStep = regexp.MustCompile(`^curate: (?:not )?kept by the curator \(step (\d+)\)`)

// Prime implements Primer: it pins the parent's fork-step decisions and
// restores the parent's latest curator verdict at or before the fork step,
// rebuilt from the decisions of the step that made it, over the fork rows
// that verdict judged.
func (c *Curate) Prime(rows []ledger.Row, rec Recorded) error {
	ds, m, steps, err := prepare(c, rows, rec)
	if err != nil {
		return err
	}
	latest := 0
	for _, st := range steps {
		for _, d := range st.Decisions {
			if sm := verdictStep.FindStringSubmatch(d.Reason); sm != nil {
				if n, err := strconv.Atoi(sm[1]); err == nil && n > latest && n <= rec.ForkStep {
					latest = n
				}
			}
		}
	}
	var v *verdict
	for _, st := range steps {
		if latest == 0 || st.Step != latest {
			continue
		}
		judged := ledger.VisibleAt(rows, latest)
		nv := verdict{step: latest, cover: len(judged), prefix: prefixDigest(judged), mask: map[string]string{}, keep: map[string]string{}}
		for _, d := range m.some(st.Decisions) {
			switch {
			case d.State == ledger.StateMasked:
				nv.mask[d.RowID] = d.Reason
			case d.State == ledger.StateFull && d.Reason == fmt.Sprintf(reasonCurateKeptF, latest):
				nv.keep[d.RowID] = d.Reason
			}
		}
		v = &nv
	}
	if v != nil {
		c.remember(*v)
	}
	c.pins.add(rows, rec.Budget, ds)
	return nil
}
