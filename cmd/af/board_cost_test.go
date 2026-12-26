package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// af board show estimates what a session cost from the prices in the viewer's
// settings file, and says when a model has none.
func TestBoardShowCost(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, simpleTeam)
	var out strings.Builder
	if err := run(ctx, []string{"board", "run", "--goal", "count the errors", "--root", root, "--db", dbPath, "--non-streaming", "--workers", "1"}, &out); err != nil {
		t.Fatal(err)
	}
	id := sessionLine.FindStringSubmatch(out.String())[1]
	show := func(settings string) string {
		t.Helper()
		file := filepath.Join(filepath.Dir(dbPath), "settings.json") // found beside the database
		if err := os.WriteFile(file, []byte(settings), 0o600); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if err := run(ctx, []string{"board", "show", id, "--db", dbPath}, &out); err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(out.String(), "\n") {
			if strings.HasPrefix(line, "cost: ") {
				return line
			}
		}
		t.Fatalf("no cost line:\n%s", out.String())
		return ""
	}
	base := os.Getenv("AF_BASE_URL")
	model := os.Getenv("AF_MODEL")
	if got := show(`{"base_url":"` + base + `"}`); !strings.Contains(got, "(priced at the fallback rate: no price set for "+model+")") {
		t.Errorf("no price: %q", got)
	}
	if got := show(`{"base_url":"` + base + `","model_facts":{"` + model + `":{"input_price_per_mtok":0,"output_price_per_mtok":0}}}`); got != "cost:     about $0.00" {
		t.Errorf("free: %q", got)
	}
	if got := show(`{"model_facts":{"m":{"input_price_per_mtok":-1,"output_price_per_mtok":0}}}`); !strings.Contains(got, "unknown: ") {
		t.Errorf("a bad settings file: %q", got)
	}
}
