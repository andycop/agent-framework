package fork

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/andycop/agent-framework/policy"
)

func TestScriptOf(t *testing.T) {
	src := "def decide(req):\n    return []\n"
	sum := sha256.Sum256([]byte(src))
	want := hex.EncodeToString(sum[:])
	cfg := func(name, source, recorded string) string {
		m := map[string]any{"policy_name": name, "policy_options": policy.Options{MaskKeep: 3, ScriptSource: source}}
		if recorded != "" {
			m[ConfigPolicyScriptSHA256] = recorded
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	if text, s := ScriptOf(cfg(policy.ScriptName, src, want)); text != src || s != want {
		t.Errorf("recorded: %q %q", text, s)
	}
	// Without a recorded sum it is computed from the source.
	if text, s := ScriptOf(cfg(policy.ScriptName, src, "")); text != src || s != want {
		t.Errorf("computed: %q %q", text, s)
	}
	for name, c := range map[string]string{
		"other policy": cfg("mask", src, ""),
		"no source":    cfg(policy.ScriptName, "  ", ""),
		"no options":   `{"policy_name":"script"}`,
		"empty config": `{}`,
		"not json":     `nope`,
	} {
		if text, s := ScriptOf(c); text != "" || s != "" {
			t.Errorf("%s: %q %q", name, text, s)
		}
	}
}
