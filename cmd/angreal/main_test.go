package main

import (
	"bufio"
	"encoding/json"
	"strings"
	"testing"
)

func TestConfirmerAllowsOnlyAnExplicitYes(t *testing.T) {
	for input, want := range map[string]bool{
		"y\n":    true,
		"YES\n":  true,
		"n\n":    false,
		"\n":     false,
		"sure\n": false,
		"":       false, // end of input
		"y":      false, // end of input before the newline
	} {
		var out strings.Builder
		c := &terminalConfirmer{in: bufio.NewReader(strings.NewReader(input)), out: &out}
		got, err := c.Confirm(t.Context(), "write_file", json.RawMessage(`{}`), "")
		if err != nil || got != want {
			t.Errorf("answer %q: allowed = %v, %v; want %v", input, got, err, want)
		}
	}
}

func TestConfirmPromptShowsEscapesVisibly(t *testing.T) {
	var out strings.Builder
	c := &terminalConfirmer{in: bufio.NewReader(strings.NewReader("n\n")), out: &out}
	args := json.RawMessage("{\"path\":\"a\x1b[2K\rsafe.txt\"}")
	if _, err := c.Confirm(t.Context(), "write_file", args, "preview\x1b[1A"); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(out.String(), 0x1b) || strings.ContainsRune(out.String(), '\r') {
		t.Fatalf("raw control characters reached the terminal: %q", out.String())
	}
	if !strings.Contains(out.String(), `\x1b[2K\x0dsafe.txt`) || !strings.Contains(out.String(), `preview\x1b[1A`) {
		t.Errorf("escapes not shown: %q", out.String())
	}
}
