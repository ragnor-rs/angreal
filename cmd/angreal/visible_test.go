package main

import "testing"

func TestVisibleNeutralisesTerminalControl(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"plain and accented": {"héllo wörld", "héllo wörld"},
		"newline and tab":    {"a\n\tb", "a\n\tb"},
		"clear screen":       {"\x1b[2Jhidden", `\x1b[2Jhidden`},
		"carriage return":    {"rm -rf /\rls", `rm -rf /\x0dls`},
		"backspace":          {"yes\b\b\bno", `yes\x08\x08\x08no`},
		"C1 CSI":             {"a\u009bb", `a\x9bb`},
		"bidi override":      {"abc\u202edef", `abc\u202edef`},
		"invalid utf-8":      {"a\xffb", `a\xffb`},
		"real replacement":   {"a�b", "a�b"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got := visible(c.in); got != c.want {
				t.Errorf("visible(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}
