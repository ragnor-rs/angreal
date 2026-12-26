package config

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestEverySettingsExampleInTheReadmeLoads(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := strings.Split(string(readme), "```toml\n")[1:]
	edits := false
	for _, block := range blocks {
		body, _, closed := strings.Cut(block, "```")
		if !closed {
			t.Fatalf("an example is not closed: %.100q", block)
		}
		env, path := testEnv(t)
		writeSettings(t, path, body)
		s, _, err := Load(env)
		if err != nil {
			t.Errorf("the example does not load: %v\n%s", err, body)
			continue
		}
		edits = edits || slices.Contains(s.Tools.Enabled, "jq_edit")
	}
	if !edits {
		t.Errorf("none of the %d examples turns jq_edit on", len(blocks))
	}
}
