package main

import (
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// mdRenderer shows a streamed answer's Markdown as formatted text on a
// terminal, one line at a time as each line completes. It renders a small
// line-based subset: ATX headings, bold and emphasis, code spans, fenced code,
// bullet and numbered lists, block quotes and links. Anything else is shown
// as written. Every piece of the model's text passes through visible, so the
// only escape sequences that reach the terminal are the renderer's own
// styling, and every line that is styled ends with a reset in the same write.
type mdRenderer struct {
	w       io.Writer
	partial string // text after the last line break, not yet shown

	inFence     bool
	fenceChar   byte
	fenceLen    int
	fenceIndent int
	fenceDepth  int // quote depth the fence was opened at

	listOpen bool
	itemCol  int // column where the latest list item's content starts
}

// write takes the next piece of the answer and shows every line it completes.
func (r *mdRenderer) write(text string) {
	r.partial += text
	for {
		i := strings.IndexByte(r.partial, '\n')
		if i < 0 {
			return
		}
		line := r.partial[:i]
		r.partial = r.partial[i+1:]
		// A CR before the line break is part of the line ending: it is not
		// read as Markdown, and still shown written out, as it always was.
		cr := ""
		if strings.HasSuffix(line, "\r") {
			line, cr = line[:len(line)-1], visible("\r")
		}
		_, _ = io.WriteString(r.w, r.render(line)+cr+"\n")
	}
}

// end shows what is left of the answer and forgets every open block, so the
// next answer starts with no styling or block carried over.
func (r *mdRenderer) end() {
	if r.partial != "" {
		_, _ = io.WriteString(r.w, r.render(r.partial))
	}
	*r = mdRenderer{w: r.w}
}

// style is a set of terminal attributes.
type style uint8

const (
	sBold style = 1 << iota
	sFaint
	sItalic
	sUnderline
)

// sgr is the sequence that resets the terminal's attributes and sets st.
func sgr(st style) string {
	var b strings.Builder
	b.WriteString("\x1b[0")
	for _, a := range []struct {
		s    style
		code string
	}{{sBold, ";1"}, {sFaint, ";2"}, {sItalic, ";3"}, {sUnderline, ";4"}} {
		if st&a.s != 0 {
			b.WriteString(a.code)
		}
	}
	b.WriteString("m")
	return b.String()
}

// styled builds one rendered line.
type styled struct {
	b   strings.Builder
	cur style
}

// text adds the model's text s in style st, made visible.
func (o *styled) text(s string, st style) {
	if s == "" {
		return
	}
	if st != o.cur {
		o.b.WriteString(sgr(st))
		o.cur = st
	}
	o.b.WriteString(visible(s))
}

func (o *styled) String() string {
	if o.cur != 0 {
		o.b.WriteString(sgr(0))
		o.cur = 0
	}
	return o.b.String()
}

func (r *mdRenderer) render(line string) string {
	var o styled
	r.block(&o, line, 0)
	return o.String()
}

// block renders a line, or what is left of it inside depth quotes.
func (r *mdRenderer) block(o *styled, s string, depth int) {
	if r.inFence && depth < r.fenceDepth {
		if rest, bar, ok := quotePrefix(s); ok {
			o.text(bar, 0)
			r.block(o, rest, depth+1)
			return
		}
		r.inFence = false // the quote holding the fence has ended
	}
	if r.inFence {
		if r.closesFence(s) {
			r.inFence = false
		}
		o.text(s, sFaint)
		return
	}
	if r.opensFence(s, depth) {
		o.text(s, sFaint)
		return
	}
	if r.asWritten(s) {
		o.text(s, 0)
		return
	}
	if content, level, ok := atxHeading(s); ok {
		r.listOpen = false
		st := sBold
		if level == 1 {
			st |= sUnderline
		}
		inline(o, content, st)
		return
	}
	if rest, bar, ok := quotePrefix(s); ok {
		o.text(bar, 0)
		r.block(o, rest, depth+1)
		return
	}
	if r.listItem(o, s) {
		return
	}
	if strings.TrimSpace(s) != "" && indentWidth(s) == 0 {
		r.listOpen = false
	}
	inline(o, s, 0)
}

// indentWidth is the column s's first non-blank character is at, with tabs
// stopping at multiples of 4.
func indentWidth(s string) int {
	col := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ':
			col++
		case '\t':
			col += 4 - col%4
		default:
			return col
		}
	}
	return col
}

// leadingSpaces is the number of spaces s starts with.
func leadingSpaces(s string) int {
	return len(s) - len(strings.TrimLeft(s, " "))
}

func (r *mdRenderer) opensFence(s string, depth int) bool {
	limit := 3
	if r.listOpen {
		limit = r.itemCol + 3
	}
	n := leadingSpaces(s)
	if n > limit {
		return false
	}
	rest := s[n:]
	if rest == "" || (rest[0] != '`' && rest[0] != '~') {
		return false
	}
	c := rest[0]
	run := len(rest) - len(strings.TrimLeft(rest, string(c)))
	if run < 3 {
		return false
	}
	if c == '`' && strings.Contains(rest[run:], "`") {
		return false
	}
	r.inFence, r.fenceChar, r.fenceLen, r.fenceIndent, r.fenceDepth = true, c, run, n, depth
	return true
}

func (r *mdRenderer) closesFence(s string) bool {
	n := leadingSpaces(s)
	if n > r.fenceIndent+3 {
		return false
	}
	rest := s[n:]
	run := len(rest) - len(strings.TrimLeft(rest, string(r.fenceChar)))
	return run >= r.fenceLen && strings.TrimRight(rest[run:], " \t") == ""
}

// asWritten says whether s is Markdown this renderer leaves alone: a table
// row, raw HTML, a reference or footnote definition, a thematic break, a
// setext underline or an indented code line.
func (r *mdRenderer) asWritten(s string) bool {
	if hasPipe(s) {
		return true
	}
	if indentWidth(s) >= 4 {
		if !r.listOpen || indentWidth(s) >= r.itemCol+4 {
			return true
		}
	}
	n := leadingSpaces(s)
	if n > 3 {
		return false
	}
	rest := strings.TrimRight(s[n:], " \t")
	if rest == "" {
		return false
	}
	if rest[0] == '<' && len(rest) > 1 {
		c, _ := utf8.DecodeRuneInString(rest[1:])
		if unicode.IsLetter(c) || c == '/' || c == '!' || c == '?' {
			return true
		}
	}
	if rest[0] == '[' {
		if end := matching(rest, 0, '[', ']'); end > 1 && end+1 < len(rest) && rest[end+1] == ':' {
			return true
		}
	}
	return thematicBreak(rest) || setextUnderline(rest)
}

// hasPipe says whether s holds a | that is neither escaped nor in a code span.
func hasPipe(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '`':
			if end, ok := codeSpanEnd(s, i); ok {
				i = end - 1
			} else {
				i += backtickRun(s, i) - 1
			}
		case '|':
			return true
		}
	}
	return false
}

func thematicBreak(s string) bool {
	c := s[0]
	if c != '-' && c != '*' && c != '_' {
		return false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case c:
			n++
		case ' ', '\t':
		default:
			return false
		}
	}
	return n >= 3
}

func setextUnderline(s string) bool {
	return strings.Trim(s, "=") == "" || strings.Trim(s, "-") == ""
}

// atxHeading returns the text of an ATX heading line and its level.
func atxHeading(s string) (string, int, bool) {
	n := leadingSpaces(s)
	if n > 3 {
		return "", 0, false
	}
	rest := s[n:]
	level := len(rest) - len(strings.TrimLeft(rest, "#"))
	if level < 1 || level > 6 || len(rest) == level || (rest[level] != ' ' && rest[level] != '\t') {
		return "", 0, false
	}
	content := strings.TrimRight(strings.TrimLeft(rest[level:], " \t"), " \t")
	// An optional closing run of #s, after a blank, is markup too.
	if closing := strings.TrimRight(content, "#"); closing != content {
		switch {
		case closing == "":
			content = ""
		case strings.HasSuffix(closing, " ") || strings.HasSuffix(closing, "\t"):
			content = strings.TrimRight(closing, " \t")
		}
	}
	if strings.TrimSpace(content) == "" {
		return "", 0, false // an empty heading is shown as written
	}
	return content, level, true
}

// quotePrefix splits a block quote marker, with the spaces before it and the
// one after it, from s, and returns what stands in for the marker.
func quotePrefix(s string) (rest, bar string, ok bool) {
	n := leadingSpaces(s)
	if n > 3 || n >= len(s) || s[n] != '>' {
		return "", "", false
	}
	rest = strings.TrimPrefix(s[n+1:], " ")
	return rest, s[:n] + "│ ", true
}

// listItem renders s if it starts a bullet or numbered list item.
func (r *mdRenderer) listItem(o *styled, s string) bool {
	n := len(s) - len(strings.TrimLeft(s, " \t"))
	rest := s[n:]
	marker := 0
	bullet := false
	switch {
	case rest == "":
		return false
	case rest[0] == '-' || rest[0] == '*' || rest[0] == '+':
		marker, bullet = 1, true
	default:
		d := 0
		for d < len(rest) && d < 9 && rest[d] >= '0' && rest[d] <= '9' {
			d++
		}
		if d == 0 || d >= len(rest) || (rest[d] != '.' && rest[d] != ')') {
			return false
		}
		marker = d + 1
	}
	after := rest[marker:]
	if after != "" && after[0] != ' ' && after[0] != '\t' {
		return false
	}
	content := strings.TrimLeft(after, " \t")
	blanks := after[:len(after)-len(content)]
	if bullet && taskBox(content) {
		o.text(s, 0)
		return true
	}
	gap := len(blanks)
	if gap > 4 || gap == 0 {
		gap = 1
	}
	r.listOpen, r.itemCol = true, indentWidth(s)+marker+gap
	if bullet {
		o.text(s[:n]+"•"+blanks, 0)
	} else {
		o.text(s[:n]+rest[:marker]+blanks, 0)
	}
	inline(o, content, 0)
	return true
}

func taskBox(s string) bool {
	for _, box := range []string{"[ ]", "[x]", "[X]"} {
		if s == box || strings.HasPrefix(s, box+" ") || strings.HasPrefix(s, box+"\t") {
			return true
		}
	}
	return false
}

// inline renders a line's inline Markdown in style base.
func inline(o *styled, s string, base style) {
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]):
			o.text(s[i+1:i+2], base)
			i += 2
		case c == '`':
			if end, ok := codeSpanEnd(s, i); ok {
				n := backtickRun(s, i)
				o.text(s[i+n:end-n], base|sFaint)
				i = end
			} else {
				n := backtickRun(s, i)
				o.text(s[i:i+n], base)
				i += n
			}
		case c == '!' && i+1 < len(s) && s[i+1] == '[':
			if _, _, end, ok := link(s, i+1); ok {
				o.text(s[i:end], base) // images are shown as written
				i = end
			} else {
				o.text("!", base)
				i++
			}
		case c == '[':
			if text, target, end, ok := link(s, i); ok {
				inline(o, text, base|sUnderline)
				o.text(" ("+target+")", base)
				i = end
			} else {
				o.text("[", base)
				i++
			}
		case c == '*' || c == '_':
			n := len(s[i:]) - len(strings.TrimLeft(s[i:], string(c)))
			if end, ok := emphasisEnd(s, i, n); ok {
				st := base | sItalic
				switch n {
				case 2:
					st = base | sBold
				case 3:
					st = base | sBold | sItalic
				}
				inline(o, s[i+n:end], st)
				i = end + n
			} else {
				o.text(s[i:i+n], base)
				i += n
			}
		default:
			_, size := utf8.DecodeRuneInString(s[i:])
			o.text(s[i:i+size], base)
			i += size
		}
	}
}

func isASCIIPunct(c byte) bool {
	return c < 0x80 && isPunct(rune(c))
}

// backtickRun is the length of the run of backticks at s[i].
func backtickRun(s string, i int) int {
	return len(s[i:]) - len(strings.TrimLeft(s[i:], "`"))
}

// codeSpanEnd returns the index just past the run of backticks that closes
// the code span opened at s[i]: the next run of the same length.
func codeSpanEnd(s string, i int) (int, bool) {
	n := backtickRun(s, i)
	for j := i + n; j < len(s); {
		if s[j] != '`' {
			j++
			continue
		}
		m := backtickRun(s, j)
		if m == n {
			return j + m, true
		}
		j += m
	}
	return 0, false
}

// link parses [text](target) at s[i], brackets and parentheses nested.
func link(s string, i int) (text, target string, end int, ok bool) {
	closeText := matching(s, i, '[', ']')
	if closeText < 0 || closeText+1 >= len(s) || s[closeText+1] != '(' {
		return "", "", 0, false
	}
	closeTarget := matching(s, closeText+1, '(', ')')
	if closeTarget < 0 {
		return "", "", 0, false
	}
	text, target = s[i+1:closeText], s[closeText+2:closeTarget]
	if text == "" || strings.TrimSpace(target) == "" {
		return "", "", 0, false
	}
	return text, target, closeTarget + 1, true
}

// matching returns the index of the close that matches the open at s[i].
func matching(s string, i int, open, close byte) int {
	depth := 0
	for j := i; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return j
			}
		}
	}
	return -1
}

// emphasisEnd returns where the run of n delimiters closing the run at s[i]
// starts. A run opens only if it is 1 to 3 long and left-flanking, and closes
// only on a right-flanking run of the same character and length; an
// underscore never opens or closes inside a word.
func emphasisEnd(s string, i, n int) (int, bool) {
	c := s[i]
	if n > 3 || !leftFlanking(s, i, n) || (c == '_' && isWordChar(before(s, i))) {
		return 0, false
	}
	for j := i + n; j < len(s); {
		switch s[j] {
		case '\\':
			j += 2
			continue
		case '`':
			if end, ok := codeSpanEnd(s, j); ok {
				j = end
			} else {
				j += backtickRun(s, j)
			}
			continue
		case c:
			m := len(s[j:]) - len(strings.TrimLeft(s[j:], string(c)))
			if m == n && rightFlanking(s, j, m) && (c != '_' || !isWordChar(after(s, j+m))) {
				return j, true
			}
			j += m
			continue
		}
		j++
	}
	return 0, false
}

// before and after are the characters around a delimiter run; a line's start
// and end read as a space.
func before(s string, i int) rune {
	if i == 0 {
		return ' '
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return r
}

func after(s string, i int) rune {
	if i >= len(s) {
		return ' '
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return r
}

func isPunct(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) }

func isWordChar(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func leftFlanking(s string, i, n int) bool {
	next, prev := after(s, i+n), before(s, i)
	return !unicode.IsSpace(next) && (!isPunct(next) || unicode.IsSpace(prev) || isPunct(prev))
}

func rightFlanking(s string, i, n int) bool {
	prev, next := before(s, i), after(s, i+n)
	return !unicode.IsSpace(prev) && (!isPunct(prev) || unicode.IsSpace(next) || isPunct(next))
}
