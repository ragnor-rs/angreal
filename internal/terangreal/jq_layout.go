package terangreal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const jqEditMaxIndentedBytes = 128 << 20

const oneLineShownIndent = "  "

var errJQLayout = errors.New("the file's layout is not one jq_edit can keep: it must be on one line, or have one value " +
	"to a line indented by 2 spaces, 4 spaces or a tab throughout, with LF line ends")

type jsonLayout struct {
	indent  string
	oneLine bool
	spaced  bool
}

type jsonText struct {
	layout   jsonLayout
	lines    []string
	trailing string
}

func readJSONText(data []byte) (jsonText, error) {
	if !utf8.Valid(data) {
		return jsonText{}, errors.New("the file is not UTF-8 text")
	}
	if err := checkOneJSONValue(data); err != nil {
		return jsonText{}, err
	}
	if hasLoneSurrogate(data) {
		return jsonText{}, errors.New("a string in the file holds half of a surrogate pair (such as \\ud800), which jq cannot keep")
	}
	body := bytes.TrimRight(data, " \t\r\n")
	compact, err := compactJSON(body)
	if err != nil {
		return jsonText{}, err
	}
	layout, err := layoutOf(body, compact)
	if err != nil {
		return jsonText{}, err
	}
	lines, err := layout.linesOf(compact)
	if err != nil {
		return jsonText{}, err
	}
	if !layout.oneLine && strings.Join(lines, "\n") != string(body) {
		return jsonText{}, errJQLayout
	}
	return jsonText{layout: layout, lines: lines, trailing: string(data[len(body):])}, nil
}

func checkOneJSONValue(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	var value json.RawMessage
	if err := dec.Decode(&value); errors.Is(err, io.EOF) {
		return errors.New("the file holds no JSON value")
	} else if err != nil {
		return fmt.Errorf("the file is not valid JSON: %w", err)
	}
	if err := dec.Decode(&value); err == nil {
		return errors.New("the file holds more than one JSON value, and jq_edit changes a file that holds one")
	} else if !errors.Is(err, io.EOF) {
		return fmt.Errorf("the file is not valid JSON: %w", err)
	}
	return nil
}

func hasLoneSurrogate(text []byte) bool {
	for i := 0; i < len(text); i++ {
		if text[i] != '\\' {
			continue
		}
		r := escapedUnit(text[i:])
		if !utf16.IsSurrogate(r) {
			i++
			continue
		}
		if utf16.DecodeRune(r, escapedUnit(text[i+6:])) == utf8.RuneError {
			return true
		}
		i += 11
	}
	return false
}

func escapedUnit(text []byte) rune {
	if len(text) < 6 || text[0] != '\\' || text[1] != 'u' {
		return -1
	}
	unit, err := strconv.ParseUint(string(text[2:6]), 16, 16)
	if err != nil {
		return -1
	}
	return rune(unit)
}

func numbersConfused(original, respelled []string) bool {
	changed := map[string]string{}
	for i, line := range respelled {
		if line == original[i] {
			continue
		}
		was, is := numberOn(original[i]), numberOn(line)
		if was == "" || exactNumber(was) == exactNumber(is) {
			continue
		}
		key := strings.TrimSuffix(line, ",")
		if other, ok := changed[key]; ok && other != exactNumber(was) {
			return true
		}
		changed[key] = exactNumber(was)
	}
	if len(changed) == 0 {
		return false
	}
	for i, line := range respelled {
		was, ok := changed[strings.TrimSuffix(line, ",")]
		if ok && exactNumber(numberOn(original[i])) != was {
			return true
		}
	}
	return false
}

func numberOn(line string) string {
	value := strings.TrimSuffix(line, ",")
	value = value[strings.LastIndexAny(value, " \t")+1:]
	if value == "" || (value[0] != '-' && (value[0] < '0' || value[0] > '9')) || strings.HasSuffix(value, `"`) {
		return ""
	}
	return value
}

func exactNumber(number string) string {
	digits, exponent, _ := strings.Cut(strings.ToLower(number), "e")
	digits, negative := strings.CutPrefix(digits, "-")
	whole, fraction, _ := strings.Cut(digits, ".")
	digits = strings.TrimLeft(whole+fraction, "0")
	sign := ""
	if negative {
		sign = "-"
	}
	if digits == "" {
		return sign + "0"
	}
	power := 0
	if exponent != "" {
		var err error
		if power, err = strconv.Atoi(exponent); err != nil {
			return number
		}
	}
	significant := strings.TrimRight(digits, "0")
	power += len(digits) - len(significant) - len(fraction)
	return sign + significant + "e" + strconv.Itoa(power)
}

func layoutOf(body, compact []byte) (jsonLayout, error) {
	_, rest, multiLine := bytes.Cut(body, []byte("\n"))
	if !multiLine {
		switch {
		case bytes.Equal(body, compact):
			return jsonLayout{indent: oneLineShownIndent, oneLine: true}, nil
		case bytes.Equal(body, spaceAfterSeparators(compact)):
			return jsonLayout{indent: oneLineShownIndent, oneLine: true, spaced: true}, nil
		}
		return jsonLayout{}, errJQLayout
	}
	indent := string(rest[:len(rest)-len(bytes.TrimLeft(rest, " \t"))])
	if !slices.Contains([]string{"  ", "    ", "\t"}, indent) {
		return jsonLayout{}, errJQLayout
	}
	return jsonLayout{indent: indent}, nil
}

func (l jsonLayout) linesOf(compact []byte) ([]string, error) {
	if mostIndentedBytes(compact, len(l.indent)) > jqEditMaxIndentedBytes {
		return nil, fmt.Errorf("the JSON is nested too deeply to lay out within %d MB", jqEditMaxIndentedBytes>>20)
	}
	var b bytes.Buffer
	if err := json.Indent(&b, compact, "", l.indent); err != nil {
		return nil, err
	}
	return strings.Split(b.String(), "\n"), nil
}

func (l jsonLayout) join(lines []string) (string, error) {
	text := strings.Join(lines, "\n")
	if !l.oneLine {
		return text, nil
	}
	compact, err := compactJSON([]byte(text))
	if err != nil {
		return "", err
	}
	if l.spaced {
		compact = spaceAfterSeparators(compact)
	}
	return string(compact), nil
}

func compactJSON(text []byte) ([]byte, error) {
	var b bytes.Buffer
	if err := json.Compact(&b, text); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func forEachOutsideStrings(compact []byte, visit func(i int, c byte)) {
	inString := false
	for i := 0; i < len(compact); i++ {
		switch c := compact[i]; {
		case inString && c == '\\':
			i++
		case c == '"':
			inString = !inString
		case !inString:
			visit(i, c)
		}
	}
}

func spaceAfterSeparators(compact []byte) []byte {
	out := make([]byte, 0, len(compact)+len(compact)/4)
	copied := 0
	forEachOutsideStrings(compact, func(i int, c byte) {
		if c == ',' || c == ':' {
			out = append(append(out, compact[copied:i+1]...), ' ')
			copied = i + 1
		}
	})
	return append(out, compact[copied:]...)
}

func mostIndentedBytes(compact []byte, indent int) int {
	size, depth := len(compact), 0
	forEachOutsideStrings(compact, func(_ int, c byte) {
		switch c {
		case '{', '[':
			depth++
			size += 1 + depth*indent
		case '}', ']':
			depth--
			size += 1 + depth*indent
		case ',':
			size += 1 + depth*indent
		case ':':
			size++
		}
	})
	return size
}

func keepOriginalSpelling(ops []diffOp, original []string) []diffOp {
	spelled := make([]diffOp, len(ops))
	next := 0
	for i := 0; i < len(ops); {
		if ops[i].kind == ' ' {
			spelled[i] = diffOp{' ', original[next]}
			next++
			i++
			continue
		}
		end := i
		removed := map[string][]string{}
		for ; end < len(ops) && ops[end].kind != ' '; end++ {
			if ops[end].kind == '-' {
				spelled[end] = diffOp{'-', original[next]}
				value := strings.TrimSuffix(ops[end].line, ",")
				removed[value] = append(removed[value], strings.TrimSuffix(original[next], ","))
				next++
			}
		}
		for ; i < end; i++ {
			if ops[i].kind != '+' {
				continue
			}
			value, comma := strings.CutSuffix(ops[i].line, ",")
			spelled[i] = ops[i]
			if same := removed[value]; len(same) > 0 {
				removed[value] = same[1:]
				spelled[i].line = same[0]
				if comma {
					spelled[i].line += ","
				}
			}
		}
	}
	return spelled
}
