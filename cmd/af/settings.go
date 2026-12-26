package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/andycop/agent-framework/serve"
)

func init() {
	register("settings", cmdSettings, "show the model settings in effect and where each comes from (never the API key)")
}

func cmdSettings(_ context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("settings", flag.ContinueOnError)
	path := fs.String("settings", "", "settings file (default: the user config directory's agent-framework/settings.json)")
	endpoints := fs.Bool("endpoints", false, "print only the endpoints in effect, one per line, tab-separated: name, base URL, "+
		"the environment variable its key comes from (empty for none); never a key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("settings: unexpected argument %q", fs.Arg(0))
	}
	v, err := serve.ShowSettings(*path, nil)
	if err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	if *endpoints {
		for _, e := range v.Named {
			fmt.Fprintf(out, "%s\t%s\t%s\n", e.Name, e.BaseURL, e.KeyVar)
		}
		return nil
	}
	fmt.Fprintf(out, "settings file: %s\n", v.Path)
	fmt.Fprintf(out, "base url:      %s (%s)\n", orDash(v.BaseURL), v.BaseURLSource)
	fmt.Fprintf(out, "model:         %s (%s)\n", orDash(v.Model), v.ModelSource)
	key := "not set"
	if v.KeySet {
		key = "set"
	}
	fmt.Fprintf(out, "api key:       %s (%s)\n", key, v.KeySource)
	if len(v.Models) > 0 {
		fmt.Fprintf(out, "models:        %s\n", strings.Join(v.Models, ", "))
	}
	roots := "none"
	if len(v.Roots) > 0 {
		roots = strings.Join(v.Roots, ", ")
	}
	fmt.Fprintf(out, "run folders:   %s (%s)\n", roots, v.RootsSource)
	if len(v.Endpoints) > 0 {
		fmt.Fprintf(out, "fork endpoints: %s\n", strings.Join(v.Endpoints, ", "))
	}
	if len(v.Named) > 0 {
		fmt.Fprintln(out, "endpoints in effect (the viewer offers these by name):")
		for _, e := range v.Named {
			key := "no key"
			switch {
			case e.KeyProblem != "":
				key = "key missing: " + e.KeyProblem
			case e.KeySet:
				key = "key set, from " + e.KeyRef
			case e.KeyRef != "":
				key = "key not set, from " + e.KeyRef
			}
			models := "models: listed by the endpoint"
			if len(e.Models) > 0 {
				models = "models by hand: " + strings.Join(e.Models, ", ")
			}
			fmt.Fprintf(out, "  %s  %s  (%s; %s)\n", e.Name, e.BaseURL, key, models)
		}
	}
	fmt.Fprintln(out, "AF_BASE_URL, AF_MODEL and AF_API_KEY in the environment take precedence over the file.")
	return nil
}
