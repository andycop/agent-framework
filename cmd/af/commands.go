package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"text/tabwriter"
)

// cmdFunc runs one command with the arguments after its name.
type cmdFunc func(ctx context.Context, args []string, out io.Writer) error

type command struct {
	name string
	help string
	fn   cmdFunc
}

// commands is the registry. Each command file adds itself from its init, so
// a new command is a new file.
var commands = map[string]command{}

// register adds a command. help is one line for the usage listing; a
// command's flags are listed by "af <command> -h". Registering a name twice
// panics at start-up.
func register(name string, fn cmdFunc, help string) {
	if _, dup := commands[name]; dup {
		panic("af: command registered twice: " + name)
	}
	commands[name] = command{name: name, help: help, fn: fn}
}

// commandNames returns the registered names, sorted.
func commandNames() []string {
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func usage(w io.Writer) {
	fmt.Fprint(w, "usage: af <command> [flags]   (\"af <command> -h\" lists its flags)\n\ncommands:\n")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, n := range commandNames() {
		fmt.Fprintf(tw, "  %s\t%s\n", n, commands[n].help)
	}
	tw.Flush()
	fmt.Fprint(w, "\nenvironment for \"run\": AF_BASE_URL, AF_MODEL, AF_API_KEY (optional)\n")
}
