package scriptpolicy

import (
	"encoding/json"
	"io"
	"os"
	"runtime/debug"
)

// init turns this process into a script worker when it was started as one
// (by runIsolated, with workerArg as the only argument). It runs before any
// main, evaluates one job from stdin, writes the result to stdout and exits,
// so a worker never reaches the program it is part of.
func init() {
	if len(os.Args) == 2 && os.Args[1] == workerArg {
		os.Exit(worker(os.Stdin, os.Stdout))
	}
}

func worker(in io.Reader, out io.Writer) int {
	debug.SetMemoryLimit(workerMemory)
	var j job
	if err := json.NewDecoder(io.LimitReader(in, maxInputBytes)).Decode(&j); err != nil {
		return writeResult(out, result{Error: "script worker: bad job: " + err.Error()})
	}
	if err := applyLimits(j.Limits); err != nil {
		return writeResult(out, result{Error: err.Error()})
	}
	ds, err := Eval(j.Source, j.Request, j.Limits)
	if err != nil {
		return writeResult(out, result{Error: err.Error()})
	}
	return writeResult(out, result{Decisions: ds})
}

func writeResult(out io.Writer, r result) int {
	if err := json.NewEncoder(out).Encode(r); err != nil {
		return 1
	}
	return 0
}
