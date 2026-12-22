package main

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// The styling the renderer writes, spelled out, so a test does not trust the
// code under test to say what its output should be.
const (
	reset   = "\x1b[0m"
	bold    = "\x1b[0;1m"
	faint   = "\x1b[0;2m"
	italic  = "\x1b[0;3m"
	under   = "\x1b[0;4m"
	boldIt  = "\x1b[0;1;3m"
	boldUnd = "\x1b[0;1;4m"
)

// rendered is what the renderer shows for a whole answer.
func rendered(answer string) string {
	var out strings.Builder
	r := &mdRenderer{w: &out}
	r.write(answer)
	r.end()
	return out.String()
}

func TestMarkdownConstructsAreShownFormatted(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"heading 1", "# Title\n", boldUnd + "Title" + reset + "\n"},
		{"heading 2", "## Sub\n", bold + "Sub" + reset + "\n"},
		{"heading 3", "### Sub\n", bold + "Sub" + reset + "\n"},
		{"heading 4", "#### Sub\n", bold + "Sub" + reset + "\n"},
		{"heading 5", "##### Sub\n", bold + "Sub" + reset + "\n"},
		{"heading 6", "###### Sub\n", bold + "Sub" + reset + "\n"},
		{"heading with emphasis", "## a *b*\n", bold + "a " + boldIt + "b" + reset + "\n"},
		{"heading closing run", "## Title ##\n", bold + "Title" + reset + "\n"},
		{"heading closing run, spaces after", "# Title #  \n", boldUnd + "Title" + reset + "\n"},
		{"heading # inside a word", "## C# notes\n", bold + "C# notes" + reset + "\n"},
		{"heading # glued to text", "# a #b\n", boldUnd + "a #b" + reset + "\n"},
		{"heading escaped closing #", "# Title \\#\n", boldUnd + "Title #" + reset + "\n"},
		{"bold", "a **b** c\n", "a " + bold + "b" + reset + " c\n"},
		{"emphasis", "*i* and _j_\n", italic + "i" + reset + " and " + italic + "j" + reset + "\n"},
		{"bold italic", "***x***\n", boldIt + "x" + reset + "\n"},
		{"italic inside bold", "**a *b* c**\n", bold + "a " + boldIt + "b" + bold + " c" + reset + "\n"},
		{"code span", "use `go test` now\n", "use " + faint + "go test" + reset + " now\n"},
		{"code span keeps markup", "`**x** _y_`\n", faint + "**x** _y_" + reset + "\n"},
		{"double backtick span", "``a ` b``\n", faint + "a ` b" + reset + "\n"},
		{"bullets", "- a\n* b\n+ c\n", "• a\n• b\n• c\n"},
		{"bullet with bold", "- **k**: v\n", "• " + bold + "k" + reset + ": v\n"},
		{"numbered", "1. x\n2. y\n", "1. x\n2. y\n"},
		{"quote", "> q\n", "│ q\n"},
		{"quote with emphasis", "> *q*\n", "│ " + italic + "q" + reset + "\n"},
		{"nested quote", "> > r\n", "│ │ r\n"},
		{"heading in quote", "> # h\n", "│ " + boldUnd + "h" + reset + "\n"},
		{"partial without newline", "**b**", bold + "b" + reset},
	} {
		if got := rendered(c.in); got != c.want {
			t.Errorf("%s: rendered %q, want %q", c.name, got, c.want)
		}
	}
}

func TestLinkShowsItsTarget(t *testing.T) {
	got := rendered("see [docs](https://example.org/page) here\n")
	want := "see " + under + "docs" + reset + " (https://example.org/page) here\n"
	if got != want {
		t.Errorf("rendered %q, want %q", got, want)
	}
	if strings.Contains(got, "\x1b]8") {
		t.Errorf("rendered %q: the target is hidden behind a terminal hyperlink", got)
	}
	// Text that names another place still shows where the link goes.
	got = rendered("[https://bank.example](https://evil.example/x)\n")
	if !strings.Contains(got, "(https://evil.example/x)") {
		t.Errorf("rendered %q, want the real target shown", got)
	}
	got = rendered("[a [b] c](https://x/(y))\n")
	if want := under + "a [b] c" + reset + " (https://x/(y))\n"; got != want {
		t.Errorf("nested brackets: rendered %q, want %q", got, want)
	}
}

func TestFencedCodeLinesAreUnchanged(t *testing.T) {
	for _, fence := range []string{"```", "~~~", "````"} {
		lines := []string{fence + "go", "**x** _y_", "# y", "- z", "\tindented with a tab", "trailing spaces  ", "> not a quote", "[t](u)", fence}
		var want strings.Builder
		for _, l := range lines {
			want.WriteString(faint + l + reset + "\n")
		}
		if got := rendered(strings.Join(lines, "\n") + "\n"); got != want.String() {
			t.Errorf("fence %s: rendered %q, want %q", fence, got, want.String())
		}
	}
	// A fence closes only on its own character, at least as long.
	got := rendered("````\n```\n~~~~\n````\nafter *x*\n")
	want := faint + "````" + reset + "\n" + faint + "```" + reset + "\n" + faint + "~~~~" + reset + "\n" + faint + "````" + reset + "\n" +
		"after " + italic + "x" + reset + "\n"
	if got != want {
		t.Errorf("rendered %q, want %q", got, want)
	}
	// Inside a quote, the bar is drawn and the code line kept.
	got = rendered("> ```\n> **x**\n> ```\n")
	want = "│ " + faint + "```" + reset + "\n" + "│ " + faint + "**x**" + reset + "\n" + "│ " + faint + "```" + reset + "\n"
	if got != want {
		t.Errorf("fence in a quote: rendered %q, want %q", got, want)
	}
}

func TestNestedListsKeepIndentationAndNumbers(t *testing.T) {
	in := "- a\n  - b\n    * c\n      + d\n- e\n3. x\n7) y\n   10. z\n1. one\n   - inner\n"
	want := "• a\n  • b\n    • c\n      • d\n• e\n3. x\n7) y\n   10. z\n1. one\n   • inner\n"
	if got := rendered(in); got != want {
		t.Errorf("rendered %q, want %q", got, want)
	}
}

func TestMarkdownOutsideTheSubsetIsShownAsWritten(t *testing.T) {
	for _, in := range []string{
		"| a | b |\n|---|---|\n| **1** | 2 |\n",
		"a | *b*\n",
		"![alt *x*](img.png)\n",
		"---\n",
		"***\n",
		"_ _ _\n",
		"Title\n===\n",
		"Title\n---\n",
		"<div>**x**</div>\n",
		"</p>\n",
		"<!-- c -->\n",
		"~~gone~~\n",
		"note[^1] here\n",
		"[^1]: *foot*\n",
		"[ref]: https://example.org *x*\n",
		"- [ ] task *x*\n",
		"- [x] done\n",
		"* [X] done\n",
		"    code **x**\n",
		"\tcode **x**\n",
		"<https://example.org>\n",
	} {
		if got := rendered(in); got != in {
			t.Errorf("rendered %q, want it as written", got)
		}
	}
}

func TestStrayMarkersAreShownAsWritten(t *testing.T) {
	for _, in := range []string{
		"2 * 3 * 4\n",
		"snake_case_name and __init__ma\n",
		"a lone ` backtick\n",
		"**unclosed\n",
		"a*b\n",
		"x * y and z *\n",
		"`` not closed `\n",
		"[text] (no link)\n",
		"[](empty)\n",
		"[t]()\n",
		"# \n",
	} {
		if got := rendered(in); got != in {
			t.Errorf("rendered %q, want it as written", got)
		}
	}
}

func TestBackslashShowsMarkupLiterally(t *testing.T) {
	for in, want := range map[string]string{
		"\\*a\\* \\_b\\_ \\`c\\`\n": "*a* _b_ `c`\n",
		"\\# not a heading\n":       "# not a heading\n",
		"\\- not a bullet\n":        "- not a bullet\n",
		"\\[t\\](u)\n":              "[t](u)\n",
		"C:\\path\\x\n":             "C:\\path\\x\n",
		"ends with \\\n":            "ends with \\\n",
		"`\\*` in code\n":           faint + "\\*" + reset + " in code\n",
	} {
		if got := rendered(in); got != want {
			t.Errorf("rendered %q from %q, want %q", got, in, want)
		}
	}
}

func TestEachLineIsShownWhenItEnds(t *testing.T) {
	var out strings.Builder
	r := &mdRenderer{w: &out}
	answer := "# A\nsome **b**\ntail *t*"
	var shown []string
	for i := 0; i < len(answer); i++ {
		r.write(answer[i : i+1])
		shown = append(shown, out.String())
	}
	if shown[2] != "" {
		t.Errorf("before the first line ended, %q was shown", shown[2])
	}
	if want := boldUnd + "A" + reset + "\n"; shown[3] != want {
		t.Errorf("after the first line ended, shown %q, want %q", shown[3], want)
	}
	firstTwo := boldUnd + "A" + reset + "\n" + "some " + bold + "b" + reset + "\n"
	if got := shown[len("# A\nsome **b**\n")-1]; got != firstTwo {
		t.Errorf("after the second line ended, shown %q, want %q", got, firstTwo)
	}
	if out.String() != firstTwo {
		t.Errorf("text after the last line break was shown before the end: %q", out.String())
	}
	r.end()
	if want := firstTwo + "tail " + italic + "t" + reset; out.String() != want {
		t.Errorf("at the end, shown %q, want %q", out.String(), want)
	}
}

// ownStyling matches the only escape sequences the renderer may write.
var ownStyling = regexp.MustCompile(`\x1b\[0(;[1-4])*m`)

// leftoverControl reports the first control character in s once the
// renderer's own styling is taken out, or "" if there is none.
func leftoverControl(s string) string {
	for _, r := range ownStyling.ReplaceAllString(s, "") {
		switch {
		case r == '\n' || r == '\t':
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || r == utf8.RuneError,
			r == 0x2028 || r == 0x2029 || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069):
			return fmt.Sprintf("%U", r)
		}
	}
	return ""
}

func TestEscapesInsideMarkdownStayVisible(t *testing.T) {
	payloads := map[string]string{
		"clear screen": "\x1b[2J",
		"window title": "\x1b]0;owned\x07",
		"colour":       "\x1b[31m",
		"carriage ret": "\r",
		"C1 CSI":       "\u009b2J",
		"RTL override": "\u202e",
		"raw byte":     "\xff",
	}
	contexts := map[string]string{
		"heading":     "# h%s\n",
		"bullet":      "- a%s\n",
		"numbered":    "1. a%s\n",
		"quote":       "> a%s\n",
		"fenced line": "```\na%s\n```\n",
		"fence line":  "```%s\nx\n```\n",
		"code span":   "`a%s`\n",
		"bold":        "**a%sb**\n",
		"emphasis":    "*a%sb*\n",
		"link text":   "[a%sb](https://x)\n",
		"link target": "[t](https://x/%s)\n",
		"table row":   "| a%s |\n",
		"indented":    "    a%s\n",
		"plain":       "plain %s\n",
		"partial":     "tail **a%s",
	}
	for pname, p := range payloads {
		for cname, ctx := range contexts {
			got := rendered(fmt.Sprintf(ctx, p))
			if bad := leftoverControl(got); bad != "" {
				t.Errorf("%s in %s: %s reached the terminal: %q", pname, cname, bad, got)
			}
			// A payload's own [ can be read as a link's bracket, so what is
			// checked is that its control character is shown written out.
			_, size := utf8.DecodeRuneInString(p)
			if want := visible(p[:size]); !strings.Contains(got, want) {
				t.Errorf("%s in %s: rendered %q, want the control character shown as %q", pname, cname, got, want)
			}
		}
	}
}

func TestCRLFLineEndsAreReadAsLineEnds(t *testing.T) {
	cr := `\x0d`
	got := rendered("```\r\n**x**\r\n```\r\nafter *y*\r\n# H\r\n")
	want := faint + "```" + reset + cr + "\n" + faint + "**x**" + reset + cr + "\n" + faint + "```" + reset + cr + "\n" +
		"after " + italic + "y" + reset + cr + "\n" + boldUnd + "H" + reset + cr + "\n"
	if got != want {
		t.Errorf("rendered %q, want %q", got, want)
	}
}

func TestSetextHeadingTextIsShownBeforeItsUnderline(t *testing.T) {
	// The text line is shown as soon as it ends, before the underline that
	// would make it a heading arrives, so it is shown as any line would be.
	got := rendered("**Title**\n---\n")
	if want := bold + "Title" + reset + "\n---\n"; got != want {
		t.Errorf("rendered %q, want %q", got, want)
	}
}

func TestEndForgetsOpenBlocks(t *testing.T) {
	var out strings.Builder
	r := &mdRenderer{w: &out}
	r.write("```\ncode")
	r.end()
	r.write("- a\n")
	r.end()
	r.write("    four spaces\n*x*\n")
	r.end()
	want := faint + "```" + reset + "\n" + faint + "code" + reset + "• a\n" + "    four spaces\n" + italic + "x" + reset + "\n"
	if out.String() != want {
		t.Errorf("rendered %q, want %q", out.String(), want)
	}
}
