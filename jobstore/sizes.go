package jobstore

import "reflect"

// size is how long a text a job sends may be, in bytes.
type size struct {
	most int
	// clip shortens a longer text instead of refusing it: for what went
	// wrong, in the words of whatever failed. A run must be able to end
	// however long its error is.
	clip bool
}

// Every text a job writes has a limit, since the server later reads many
// records at a time (a list of runs, a board). A name, an id or a word is
// short, and so is any field not named below: a new one is limited until
// someone decides otherwise.
var (
	shortText = size{most: 500}
	// noteText holds a sentence or a paragraph the tools cap at 4000
	// characters or fewer, a path, or an id a provider made (some carry a
	// signature inside).
	noteText = size{most: 16 << 10}
	// longText holds a report, the longest text a tool accepts (20,000
	// characters), or a session's settings.
	longText = size{most: 96 << 10}
	// bodyText holds a whole prompt, reply or file.
	bodyText = size{most: 1 << 20}

	shortClip = size{most: 500, clip: true}
	errorText = size{most: 16 << 10, clip: true}
)

func (s size) check(v reflect.Value) error {
	n := v.Len()
	switch {
	case n <= s.most:
		return nil
	case s.clip:
		v.SetString(clip(v.String(), s.most-3))
		return nil
	}
	return refusef("a text of %d bytes, at most %d", n, s.most)
}

// fieldSizes are the texts in records that are not short, by type and field.
var fieldSizes = map[string]size{
	"store.Run.Task": bodyText, "store.Run.Error": errorText, "store.Run.FinalText": bodyText, "store.Run.ConfigJSON": bodyText,
	"store.RunLinks.AxesJSON":    noteText,
	"store.ScopeTarget.Location": noteText,

	"ledger.Row.ToolName": noteText, "ledger.Row.CallID": noteText,
	"policy.Decision.Text": bodyText, "policy.Decision.Reason": errorText,
	"store.Call.Error": errorText, "store.Call.PolicyError": errorText, "store.Call.StopReason": shortClip,
	"store.AuxCall.Error":     errorText,
	"store.GateDecision.Tool": noteText, "store.GateDecision.CallID": noteText,
	"store.GateDecision.Reason": errorText, "store.GateDecision.Target": errorText,

	"store.Group.Label": noteText, "store.Group.SpecJSON": bodyText,
	"store.GroupEdit.Name": noteText, "store.GroupEdit.Note": noteText, "store.GroupEdit.JSON": bodyText,

	"store.Session.Goal": noteText, "store.Session.ConfigJSON": longText, "store.Session.BriefJSON": longText, "store.Session.AxesJSON": noteText,
	"store.SeedGoal.Text": longText, "store.SeedGoal.Answer": longText, "store.SeedGoal.Report": longText,
	"store.Task.Title": noteText, "store.Task.Detail": longText, "store.Task.Result": longText, "store.Task.InvalidReason": noteText,
	"store.Finding.Text": longText, "store.Finding.RefsJSON": noteText, "store.Finding.RetractReason": noteText,
	"store.Event.DataJSON":    {most: maxEvent},
	"store.Report.Text":       longText,
	"store.Decision.Question": noteText, "store.Decision.Options": noteText, "store.Decision.Default": noteText, "store.Decision.FailOption": noteText,
	"store.Decision.Context": longText, "store.Decision.Answer": noteText, "store.Decision.Note": noteText,
	"store.SiteAsk.Why": noteText, "store.SiteAsk.Evidence": noteText,
	"store.Direction.Text": noteText, "store.Direction.Result": noteText,
	"store.Assessment.Body": longText, "store.Assessment.Author": noteText,
}

func fieldSize(t reflect.Type, field string) size {
	if s, ok := fieldSizes[t.String()+"."+field]; ok {
		return s
	}
	return shortText
}

// argSizes are the texts given on their own that are not short, by method
// and place after the context.
var argSizes = map[string]map[int]size{
	"FinishRun":           {2: shortClip, 3: errorText, 4: bodyText},
	"CompleteTask":        {4: longText},
	"AutoCompleteTask":    {3: longText},
	"ReleaseTask":         {3: errorText},
	"DropTask":            {2: errorText},
	"InvalidateTask":      {2: noteText},
	"RetractFinding":      {2: noteText},
	"CancelDecision":      {2: errorText},
	"AnswerDecision":      {2: noteText, 3: noteText},
	"AddGoal":             {1: noteText, 3: noteText},
	"CreateSeededSession": {4: noteText},
	"StartWebFetch":       {2: noteText},
	"StartCommand":        {2: noteText},
	"EndSession":          {2: {most: 96 << 10, clip: true}},
	"FinishSession":       {2: {most: 96 << 10, clip: true}},
}

func argSize(method string, i int) size {
	if s, ok := argSizes[method][i]; ok {
		return s
	}
	return shortText
}
