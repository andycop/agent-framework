package fork

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/andycop/agent-framework/policy"
)

// ScriptOf reads, for display only, the script a run's scripted policy ran:
// the source recorded in the run's config_json policy options, and its
// sha256 (the recorded one, else computed from the source). It returns
// empty strings for a run that did not use the scripted policy, has no
// recorded source, or whose config cannot be read. It never builds or runs
// anything.
func ScriptOf(configJSON string) (text, sum string) {
	var c struct {
		PolicyName    string          `json:"policy_name"`
		PolicyOptions *policy.Options `json:"policy_options"`
		SHA256        string          `json:"policy_script_sha256"`
	}
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return "", ""
	}
	if c.PolicyName != policy.ScriptName || c.PolicyOptions == nil || strings.TrimSpace(c.PolicyOptions.ScriptSource) == "" {
		return "", ""
	}
	text = c.PolicyOptions.ScriptSource
	sum = c.SHA256
	if sum == "" {
		s := sha256.Sum256([]byte(text))
		sum = hex.EncodeToString(s[:])
	}
	return text, sum
}
