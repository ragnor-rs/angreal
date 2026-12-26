package terangreal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const issueJSON = `{
  "title": "Old",
  "labels": [
    "a",
    "b",
    "c"
  ],
  "n": 1
}
`

func jqEditSandbox(t *testing.T) (tool *JQEdit, out, secret string) {
	t.Helper()
	readable, out, secret := writeSandbox(t)
	write(t, filepath.Join(out, "issue.json"), issueJSON)
	write(t, filepath.Join(readable, "readable.json"), issueJSON)
	write(t, filepath.Join(secret, "key.json"), `{"secret":"TOP SECRET JSON"}`)
	return &JQEdit{Roots: openRoots(t, out), Readable: openRoots(t, readable)}, out, secret
}

func editArgs(t *testing.T, path, filter string) json.RawMessage {
	t.Helper()
	return args(t, map[string]any{"path": path, "filter": filter})
}

func readBack(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func confirmEdit(t *testing.T, tool *JQEdit, path, filter string) string {
	t.Helper()
	a := editArgs(t, path, filter)
	diff, err := tool.Preview(t.Context(), a)
	if err != nil {
		t.Fatalf("preview of %.100s: %v", filter, err)
	}
	if _, err := tool.Run(t.Context(), a); err != nil {
		t.Fatalf("run of %.100s: %v", filter, err)
	}
	return diff
}

func refusedEdit(t *testing.T, tool *JQEdit, path, filter string) string {
	t.Helper()
	a := editArgs(t, path, filter)
	if diff, err := tool.Preview(t.Context(), a); !errors.Is(err, ErrRefused) {
		t.Errorf("preview of %.100s on %s = %.300q, %v; want a refusal", filter, path, diff, err)
	}
	got, err := tool.Run(t.Context(), a)
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("run of %.100s on %s = %q, %v; want a refusal", filter, path, got, err)
	}
	return err.Error()
}

func TestJQEditTakesAPathAndAFilterOnly(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	var schema struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
		Required   []string `json:"required"`
		Additional *bool    `json:"additionalProperties"`
	}
	if err := json.Unmarshal(tool.Spec().Parameters, &schema); err != nil {
		t.Fatal(err)
	}
	if len(schema.Properties) != 2 || schema.Properties["path"].Type != "string" || schema.Properties["filter"].Type != "string" ||
		strings.Join(schema.Required, ",") != "path,filter" || schema.Additional == nil || *schema.Additional {
		t.Errorf("schema = %s, want path and filter only, both required", tool.Spec().Parameters)
	}

	before := snapshot(t, out)
	for name, a := range map[string]map[string]any{
		"a third argument": {"path": "issue.json", "filter": ".n = 2", "content": "x"},
		"no filter":        {"path": "issue.json"},
		"blank filter":     {"path": "issue.json", "filter": " "},
		"no path":          {"filter": ".n = 2"},
	} {
		if got, err := tool.Run(t.Context(), args(t, a)); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: run = %q, %v; want a refusal", name, got, err)
		}
	}
	sameTree(t, "bad arguments", before, snapshot(t, out))
}

func TestJQEditWritesWhatTheFilterReturnedAndShowsIt(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	if err := os.Chmod(filepath.Join(out, "issue.json"), 0o640); err != nil {
		t.Fatal(err)
	}
	got := confirmEdit(t, tool, "issue.json", `.title = "New title"`)
	want := "jq_edit changes issue.json (76 bytes now, 82 after)\n--- issue.json\n+++ issue.json\n@@ -1,5 +1,5 @@\n {\n" +
		"-  \"title\": \"Old\",\n+  \"title\": \"New title\",\n   \"labels\": [\n     \"a\",\n     \"b\","
	if got != want {
		t.Errorf("preview:\n%s\nwant:\n%s", got, want)
	}
	if data := readBack(t, filepath.Join(out, "issue.json")); data != strings.Replace(issueJSON, "Old", "New title", 1) {
		t.Errorf("issue.json = %s", data)
	}
	if info, _ := os.Stat(filepath.Join(out, "issue.json")); info.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, want 0640 kept", info.Mode().Perm())
	}

	confirmEdit(t, tool, "issue.json", "del(.labels[2])")
	if data := readBack(t, filepath.Join(out, "issue.json")); !strings.Contains(data, "\"a\",\n    \"b\"\n  ],") {
		t.Errorf("after del(.labels[2]), issue.json = %s", data)
	}
}

func TestJQEditOnlyChangesAnExistingFile(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	before := snapshot(t, out)
	for _, path := range []string{"missing.json", "missing/dir/issue.json"} {
		if msg := refusedEdit(t, tool, path, "."); !strings.Contains(msg, "does not exist") {
			t.Errorf("%s: %s", path, msg)
		}
	}
	sameTree(t, "missing file", before, snapshot(t, out))
}

func TestJQEditLeavesTheFileWhereTheFilterOrTheFileIsWrong(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	for name, content := range map[string]string{
		"cut.json":     `{"a": 1,`,
		"trailing.txt": `{"a":1} x`,
		"empty.json":   "",
		"latin1.json":  "{\"a\":\"\xe9\"}",
		"two.json":     "{\"a\":1}\n{\"a\":2}\n",
		"row.json":     `1 2`,
		"list.json":    "[1,2]",
		"repeated.json": `{
  "a": 1,
  "a": 2
}`,
	} {
		write(t, filepath.Join(out, name), content)
	}
	before := snapshot(t, out)
	for _, c := range []struct{ path, filter, why string }{
		{"issue.json", ".[", "compile error"},
		{"issue.json", `error("custom failure")`, "custom failure"},
		{"issue.json", `., error("custom failure")`, "custom failure"},
		{"issue.json", "empty", "no value"},
		{"issue.json", "., .", "more than one value"},
		{"issue.json", ".", "changes nothing"},
		{"issue.json", ".title", "returned a string where the file holds an object"},
		{"issue.json", ".titel", "returned null where the file holds an object"},
		{"list.json", "{a: .}", "returned an object where the file holds an array"},
		{"cut.json", ".a = 2", "not valid JSON"},
		{"trailing.txt", ".a = 2", "not valid JSON"},
		{"empty.json", ".a = 2", "no JSON value"},
		{"latin1.json", ".a = 2", "not UTF-8"},
		{"two.json", ".a = 3", "more than one JSON value"},
		{"row.json", "3", "more than one JSON value"},
		{"repeated.json", ".a = 3", "same key twice"},
	} {
		if msg := refusedEdit(t, tool, c.path, c.filter); !strings.Contains(msg, c.why) {
			t.Errorf("%s on %s: %q does not say %q", c.filter, c.path, msg, c.why)
		}
	}
	sameTree(t, "refused edits", before, snapshot(t, out))
}

func TestJQEditKeepsAnUnreadableFileFromTheModel(t *testing.T) {
	readable, writable := t.TempDir(), t.TempDir()
	const text = `{"secret":"WRITABLE ONLY","n":7}`
	write(t, filepath.Join(writable, "w.json"), text)
	write(t, filepath.Join(readable, "w.json"), `{"secret":"another file"}`)
	tool := &JQEdit{Roots: openRoots(t, writable), Readable: openRoots(t, readable)}
	for filter, why := range map[string]string{
		"error(tojson)":                "not in a readable folder",
		".secret | tonumber":           "not in a readable folder",
		"(tojson | stderr) | error":    "not in a readable folder",
		".n as $n | [range($n)] | .[]": "more than one value",
		`error("custom failure")`:      "custom failure",
		".[":                           "compile error",
	} {
		msg := refusedEdit(t, tool, "w.json", filter)
		if !strings.Contains(msg, why) || strings.Contains(msg, "WRITABLE") || strings.Contains(msg, "7 values") {
			t.Errorf("%s: %q, want %q and nothing of the file", filter, msg, why)
		}
	}
	a := editArgs(t, "w.json", `.pad = "xxxxxxx"`)
	if got, err := tool.Run(t.Context(), a); err != nil || got != "edited w.json" {
		t.Errorf("run = %q, %v; want the path alone", got, err)
	}

	write(t, filepath.Join(writable, "w.json"), text)
	tool.Readable = openRoots(t, writable)
	if msg := refusedEdit(t, tool, "w.json", "error(tojson)"); !strings.Contains(msg, "WRITABLE ONLY") {
		t.Errorf("a readable file's error is withheld: %s", msg)
	}
}

func TestJQEditRefusesValuesJQCannotTellApart(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	path := filepath.Join(out, "f.json")
	for _, c := range []struct{ first, second, why string }{
		{`"\udc00"`, `"\udc01"`, "surrogate"},
		{`"\ud800"`, `"x"`, "surrogate"},
		{`"\ud800\ud800\udc00"`, `"x"`, "surrogate"},
		{"1.7976931348623157e+308", "-0", ""},
		{"1e1000", "10e999", ""},
		{`"\ud83d\ude00"`, `"\\ud800"`, ""},
		{"1.0", "1", ""},
	} {
		text := "[\n  " + c.first + ",\n  " + c.second + "\n]\n"
		write(t, path, text)
		if c.why != "" {
			if msg := refusedEdit(t, tool, "f.json", "del(.[1])"); !strings.Contains(msg, c.why) {
				t.Errorf("%s, %s: %s", c.first, c.second, msg)
			}
			if got := readBack(t, path); got != text {
				t.Errorf("%s, %s: the file changed to %q", c.first, c.second, got)
			}
			continue
		}
		confirmEdit(t, tool, "f.json", ". + [5]")
		if got := readBack(t, path); got != strings.Replace(text, "\n]", ",\n  5\n]", 1) {
			t.Errorf("%s, %s: file = %q", c.first, c.second, got)
		}
	}

	for _, c := range [][2]string{
		{"1e1000", "2e1000"},
		{"2e1000", "1.7976931348623157e+308"},
		{"12345678901234567890", "12345678901234567891"},
		{"0.1234567890123456789", "0.1234567890123456788"},
	} {
		text := "[\n  " + c[0] + ",\n  " + c[1] + "\n]\n"
		write(t, path, text)
		_, err := tool.Run(t.Context(), editArgs(t, "f.json", "del(.[1])"))
		got := readBack(t, path)
		if err == nil && got != "[\n  "+c[0]+"\n]\n" {
			t.Errorf("%v: the wrong number was removed: %q", c, got)
		}
		if err != nil && (got != text || !strings.Contains(err.Error(), "different numbers")) {
			t.Errorf("%v: file = %q, err = %v", c, got, err)
		}
	}
}

func TestNumbersConfusedByJQAreFound(t *testing.T) {
	for _, c := range []struct {
		name                string
		original, respelled []string
		want                bool
	}{
		{"both respelled", []string{"[", "  1e1000,", "  2e1000", "]"}, []string{"[", "  1.7e+308,", "  1.7e+308", "]"}, true},
		{"one is what jq prints", []string{"[", "  1.7e+308,", "  2e1000", "]"}, []string{"[", "  1.7e+308,", "  1.7e+308", "]"}, true},
		{"under a key", []string{`  "id": 12345678901234567890,`, `  "id": 12345678901234567891`}, []string{`  "id": 12345678901234567000,`, `  "id": 12345678901234567000`}, true},
		{"under other keys", []string{`  "a": 12345678901234567890,`, `  "b": 12345678901234567891`}, []string{`  "a": 12345678901234567000,`, `  "b": 12345678901234567000`}, false},
		{"one value, two spellings", []string{"  1e1000,", "  10e999"}, []string{"  1.7e+308,", "  1.7e+308"}, false},
		{"only the spelling differs", []string{"  1.0,", "  1"}, []string{"  1,", "  1"}, false},
		{"a respelled string", []string{`  "\u00e9 5",`, `  "é 5"`}, []string{`  "é 5",`, `  "é 5"`}, false},
	} {
		if got := numbersConfused(c.original, c.respelled); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestExactNumberComparesValuesNotSpelling(t *testing.T) {
	for _, same := range [][]string{
		{"1", "1.0", "1e0", "10e-1", "0.1E+1", "100e-2"},
		{"0", "0.000", "0e7"},
		{"-1.50", "-15e-1"},
		{"1000", "1e3", "1E+3"},
	} {
		for _, n := range same {
			if exactNumber(n) != exactNumber(same[0]) {
				t.Errorf("%s and %s read as different: %s, %s", n, same[0], exactNumber(n), exactNumber(same[0]))
			}
		}
	}
	seen := map[string]string{}
	for _, n := range []string{"1", "-1", "10", "0.1", "0", "-0", "1e1000", "2e1000", "1e99999999999999999999", "1e99999999999999999998"} {
		if other, ok := seen[exactNumber(n)]; ok {
			t.Errorf("%s and %s read as the same", n, other)
		}
		seen[exactNumber(n)] = n
	}
}

func TestJQEditFilterReachesNothingButTheNamedFile(t *testing.T) {
	tool, out, secret := jqEditSandbox(t)
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, ".jq"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	for _, dir := range []string{secret, out, filepath.Join(home, ".jq")} {
		write(t, filepath.Join(dir, "data.json"), `{"secret":"TOP SECRET JSON"}`)
		write(t, filepath.Join(dir, "m.jq"), `module {secret: "TOP SECRET META"}; def leak: "TOP SECRET MODULE";`)
	}

	for _, filter := range []string{
		`import "data" as $d {search: "` + secret + `"}; .n = $d`,
		`include "m" {search: "` + secret + `"}; .n = leak`,
		`import "m" as m {search: "` + secret + `"}; .n = m::leak`,
		`include "m"; .n = leak`,
		`import "data" as $d; .n = $d`,
		`include "` + filepath.Join(secret, "m") + `"; .n = leak`,
		"\n\t  include \"m\" {search: \"" + secret + "\"}; .n = leak",
		"# note\ninclude \"m\" {search: \"" + secret + "\"}; .n = leak",
		"# note \\\ninclude \"m\" {search: \"" + secret + "\"}; .n = leak",
		`module {}; include "m" {search: "` + secret + `"}; .n = leak`,
		`import "data" as $d {search: ["` + secret + `"]}; .n = $d`,
		`import "data" as $d {search: "../secret"}; .n = $d`,
		`.n = ("m" | modulemeta)`,
		`.n = ("data" | modulemeta)`,
		`.n = leak`,
		`.n = input`,
		`.n = [inputs]`,
		`.n = input_filename`,
		`.n = get_search_list`,
	} {
		write(t, filepath.Join(out, "issue.json"), issueJSON)
		a := editArgs(t, "issue.json", filter)
		diff, err := tool.Preview(t.Context(), a)
		seen := diff + fmt.Sprint(err)
		got, err := tool.Run(t.Context(), a)
		seen += got + fmt.Sprint(err) + readBack(t, filepath.Join(out, "issue.json"))
		if strings.Contains(seen, "TOP SECRET") {
			t.Errorf("%s brought in another file: %q", filter, seen)
		}
	}
}

func TestJQEditFilterSeesNoneOfTheHarnessEnvironment(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	t.Setenv("ANGREAL_TEST_CREDENTIAL", "s3cr3t-credential-value")
	for _, filter := range []string{".e = $ENV", ".e = env"} {
		write(t, filepath.Join(out, "issue.json"), issueJSON)
		diff := confirmEdit(t, tool, "issue.json", filter)
		data := readBack(t, filepath.Join(out, "issue.json"))
		if strings.Contains(diff+data, "s3cr3t-credential-value") {
			t.Errorf("%s: the credential reached the diff or the file:\n%s", filter, diff)
		}
		var doc struct {
			E map[string]string `json:"e"`
		}
		if err := json.Unmarshal([]byte(data), &doc); err != nil || doc.E == nil {
			t.Fatalf("%s: e is not an object: %v\n%s", filter, err, data)
		}
		for k, v := range doc.E {
			if ours, ok := os.LookupEnv(k); ok && ours == v {
				t.Errorf("%s: jq sees angreal's %s=%q", filter, k, v)
			}
		}
	}
}

func TestJQEditFilterIsNeverAnOptionNorShell(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	number := filepath.Join(out, "number.json")
	write(t, number, "2\n")
	confirmEdit(t, tool, "number.json", "-.")
	if data := readBack(t, number); data != "-2\n" {
		t.Errorf("after -. the file is %q, want -2", data)
	}
	for _, filter := range []string{"-n", "--rawfile"} {
		if msg := refusedEdit(t, tool, "number.json", filter); !strings.Contains(msg, "is not defined") {
			t.Errorf("%s: %s", filter, msg)
		}
	}

	marker := filepath.Join(t.TempDir(), "pwned")
	for _, filter := range []string{
		`.title = "$(touch ` + marker + `)"`, ".title = \"`touch " + marker + "`\"", `.n = 2; touch ` + marker, `.n = 2 | touch ` + marker,
	} {
		_, _ = tool.Run(t.Context(), editArgs(t, "issue.json", filter))
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("filter %q ran a shell command", filter)
		}
	}
	confirmEdit(t, tool, "issue.json", `.title = "$(id); | ls"`)
	if data := readBack(t, filepath.Join(out, "issue.json")); !strings.Contains(data, `"title": "$(id); | ls",`) {
		t.Errorf("shell characters were not kept as text: %s", data)
	}
}

func TestJQEditStopsAFilterThatNeverEnds(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	if got := jqTimeout(tool.Timeout); got != 10*time.Second {
		t.Errorf("the default time limit is %s, want 10s", got)
	}
	tool.Timeout = 500 * time.Millisecond
	for _, filter := range []string{"repeat(.)", "repeat(.) | empty"} {
		start := time.Now()
		if msg := refusedEdit(t, tool, "issue.json", filter); !strings.Contains(msg, "time limit") {
			t.Errorf("%s: %s", filter, msg)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("%s: stopping it twice took %s", filter, took)
		}
	}
	if data := readBack(t, filepath.Join(out, "issue.json")); data != issueJSON {
		t.Errorf("the file changed: %s", data)
	}
	tool.Timeout = 0
	confirmEdit(t, tool, "issue.json", ".n = 2")
}

func TestJQEditReportsACancelledTurnAsCancelled(t *testing.T) {
	tool, _, _ := jqEditSandbox(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := tool.Preview(ctx, editArgs(t, "issue.json", ".n = 2")); !errors.Is(err, context.Canceled) || errors.Is(err, ErrRefused) {
		t.Errorf("err = %v, want the cancellation itself", err)
	}
}

func TestJQEditWithoutJQIsAToolError(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	tool.Binary = "angreal-test-no-such-jq"
	if msg := refusedEdit(t, tool, "issue.json", ".n = 2"); !strings.Contains(msg, "not available") {
		t.Errorf("message = %s", msg)
	}
	if data := readBack(t, filepath.Join(out, "issue.json")); data != issueJSON {
		t.Errorf("the file changed: %s", data)
	}
}

func TestJQEditStaysInsideTheWritableRoots(t *testing.T) {
	tool, out, secret := jqEditSandbox(t)
	tmp := filepath.Dir(secret)
	if err := os.Symlink(filepath.Join(secret, "key.json"), filepath.Join(out, "link.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("issue.json", filepath.Join(out, "inner.json")); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, tmp)
	for _, path := range []string{
		"../../secret/key.json",
		filepath.Join(secret, "key.json"),
		"escape/key.json",
		filepath.Join(out, "escape", "key.json"),
		"link.json",
		"inner.json",
		"../readable.json",
		filepath.Join(filepath.Dir(out), "readable.json"),
		"dir", "dir/", ".",
		"a\u202eb.json",
	} {
		if msg := refusedEdit(t, tool, path, ".n = 2"); strings.Contains(msg, "TOP SECRET") {
			t.Errorf("%s: the refusal carries the file: %s", path, msg)
		}
	}
	none := &JQEdit{Roots: &Roots{}}
	refusedEdit(t, none, "issue.json", ".n = 2")
	sameTree(t, "outside the writable roots", before, snapshot(t, tmp))
}

func TestJQEditRefusesAFileThatChangedAfterTheDiff(t *testing.T) {
	for name, change := range map[string]func(path string) error{
		"rewritten": func(path string) error { return os.WriteFile(path, []byte(`{"n":"newer"}`), 0o600) },
		"removed":   os.Remove,
	} {
		tool, out, _ := jqEditSandbox(t)
		a := editArgs(t, "issue.json", ".n = 2")
		if _, err := tool.Preview(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		if err := change(filepath.Join(out, "issue.json")); err != nil {
			t.Fatal(err)
		}
		before := snapshot(t, out)
		if got, err := tool.Run(t.Context(), a); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: run = %q, %v; want a refusal", name, got, err)
		}
		sameTree(t, name, before, snapshot(t, out))
	}
}

func TestJQEditWritesTheValueTheDiffShowed(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	a := editArgs(t, "issue.json", ".n = now")
	diff, err := tool.Preview(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := tool.Run(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	_, shown, found := strings.Cut(diff, "\n+  \"n\": ")
	shown, _, _ = strings.Cut(shown, "\n")
	if got := readBack(t, filepath.Join(out, "issue.json")); !found || !strings.HasSuffix(got, "\n  \"n\": "+shown+"\n}\n") {
		t.Errorf("the diff showed %q and the file is\n%s", shown, got)
	}
}

func TestJQEditFailingPartwayLeavesTheOriginal(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	saved := writeContent
	t.Cleanup(func() { writeContent = saved })
	writeContent = func(w io.Writer, s string) error {
		_, _ = io.WriteString(w, s[:len(s)/2])
		return errors.New("disk full")
	}
	before := snapshot(t, out)
	if got, err := tool.Run(t.Context(), editArgs(t, "issue.json", ".n = 2")); err == nil {
		t.Errorf("the failed write was reported as done: %q", got)
	}
	sameTree(t, "failed write", before, snapshot(t, out))
}

func TestJQEditKeepsTheLayoutAndEveryOtherByte(t *testing.T) {
	indented := func(unit string) string {
		return strings.ReplaceAll(`{
~"small": 1e-06,
~"id": 12345678901234567890,
~"name": "caf\u00e9 \/ <b>, {x: [1]} \"q\" é",
~"empty": {},
~"list": [
~~1.0,
~~[],
~~{
~~~"k": -0.0
~~}
~],
~"n": 1,
~"last": 1E5
}`, "~", unit)
	}
	for name, text := range map[string]string{
		"one line":         `{"small":1e-06,"id":12345678901234567890,"name":"caf\u00e9 \/ <b>, {x: [1]} \"q\" é","list":[1.0,[],{"k":-0.0}],"n":1,"last":1E5}`,
		"one line, spaced": `{"small": 1e-06, "id": 12345678901234567890, "name": "caf\u00e9 \/ <b>, {x: [1]} \"q\" é", "list": [1.0, [], {"k": -0.0}], "n": 1, "last": 1E5}`,
		"2 spaces":         indented("  "),
		"4 spaces":         indented("    "),
		"tab":              indented("\t"),
	} {
		for _, end := range []string{"", "\n", "\r\n", "\n\n"} {
			tool, out, _ := jqEditSandbox(t)
			path := filepath.Join(out, "f.json")
			write(t, path, text+end)
			diff := confirmEdit(t, tool, "f.json", ".n = 2")
			want := strings.Replace(strings.Replace(text, `"n":1`, `"n":2`, 1), `"n": 1`, `"n": 2`, 1) + end
			if got := readBack(t, path); got != want {
				t.Errorf("%s ending %q:\n%s\nwant:\n%s", name, end, got, want)
			}
			if oneLine := !strings.Contains(text, "\n"); strings.Contains(diff, "stays on one line") != oneLine {
				t.Errorf("%s: the prompt about one line is wrong:\n%s", name, diff)
			}
			if strings.Contains(text, "\n") && strings.Contains(diff, "No newline at end") != (end == "") {
				t.Errorf("%s ending %q: the last line is shown wrongly:\n%s", name, end, diff)
			}

			confirmEdit(t, tool, "f.json", "del(.last)")
			if got := readBack(t, path); !strings.Contains(got, "12345678901234567890") || strings.Contains(got, "1E5") || !strings.HasSuffix(got, "}"+end) {
				t.Errorf("%s: after removing the last field:\n%s", name, got)
			}
			confirmEdit(t, tool, "f.json", "del(.n) | .small as $s | del(.small) | .small = $s")
			if got := readBack(t, path); !strings.Contains(got, "1.0") || strings.Contains(got, `"n"`) {
				t.Errorf("%s: after moving a field:\n%s", name, got)
			}
		}
	}
}

func TestJQEditKeepsTheSpellingOfALineThatOnlyLosesItsComma(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	path := filepath.Join(out, "f.json")
	write(t, path, "{\n  \"a\": \"\\u00e9\",\n  \"b\": 1\n}\n")
	confirmEdit(t, tool, "f.json", "del(.b)")
	if got := readBack(t, path); got != "{\n  \"a\": \"\\u00e9\"\n}\n" {
		t.Errorf("file = %q", got)
	}
}

func TestJQEditRefusesAnyOtherLayout(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	for name, text := range map[string]string{
		"three.json":   "{\n   \"n\": 1\n}\n",
		"mixed.json":   "{\n  \"a\": {\n      \"b\": 1\n  },\n  \"n\": 1\n}\n",
		"array.json":   "{\n  \"a\": [1, 2],\n  \"n\": 1\n}\n",
		"crlf.json":    "{\r\n  \"n\": 1\r\n}\r\n",
		"flat.json":    "{\n\"n\": 1\n}\n",
		"leading.json": "\n{\"n\":1}\n",
		"half.json":    `{"n": 1,"m": 2}`,
	} {
		write(t, filepath.Join(out, name), text)
		if msg := refusedEdit(t, tool, name, ".n = 2"); !strings.Contains(msg, "layout") {
			t.Errorf("%s: %s", name, msg)
		}
		if got := readBack(t, filepath.Join(out, name)); got != text {
			t.Errorf("%s changed to %q", name, got)
		}
	}
}

func longObject(fields int) map[string]string {
	var lines []string
	for i := range fields {
		lines = append(lines, fmt.Sprintf(`"f%d": %d`, i, i))
	}
	return map[string]string{
		"compact.json":  "{" + strings.ReplaceAll(strings.Join(lines, ","), ": ", ":") + "}",
		"spaced.json":   "{" + strings.Join(lines, ", ") + "}",
		"two.json":      "{\n  " + strings.Join(lines, ",\n  ") + "\n}\n",
		"four.json":     "{\n    " + strings.Join(lines, ",\n    ") + "\n}\n",
		"tab.json":      "{\n\t" + strings.Join(lines, ",\n\t") + "\n}\n",
		"no-final.json": "{\n  " + strings.Join(lines, ",\n  ") + "\n}",
	}
}

func TestJQEditShowsAFewLinesAroundAChangedField(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	for name, text := range longObject(300) {
		write(t, filepath.Join(out, name), text)
		diff := confirmEdit(t, tool, name, `.f150 = "changed"`)
		_, hunks, _ := strings.Cut(diff, "\n+++ ")
		kinds := map[byte]int{}
		for _, line := range strings.Split(hunks, "\n")[1:] {
			kinds[line[0]]++
		}
		if kinds['@'] != 1 || kinds['-'] != 1 || kinds['+'] != 1 || kinds[' '] != 2*diffContext || len(kinds) != 4 {
			t.Errorf("%s: lines by kind = %v in\n%s", name, kinds, diff)
		}
		if !strings.Contains(diff, "@@ -149,7 +149,7 @@") {
			t.Errorf("%s: hunk header wrong:\n%s", name, diff)
		}
	}
}

func TestJQEditOnALongFileShowsOnlyTheChangedPlaces(t *testing.T) {
	tool, out, _ := jqEditSandbox(t)
	for _, name := range []string{"compact.json", "two.json"} {
		write(t, filepath.Join(out, name), longObject(60_000)[name])
		diff := confirmEdit(t, tool, name, `.f1 = "first" | .f59998 = "last"`)
		if n := strings.Count(diff, "\n"); n >= 40 || strings.Count(diff, "@@ -") != 2 {
			t.Errorf("%s: the diff has %d lines:\n%.2000s", name, n, diff)
		}
		if !strings.Contains(diff, "@@ -59997,6 +59997,6 @@") {
			t.Errorf("%s: the second hunk is numbered wrongly:\n%.2000s", name, diff)
		}
		if got := readBack(t, filepath.Join(out, name)); !strings.Contains(got, `"first"`) || !strings.Contains(got, `"last"`) || strings.Count(got, `"f`) != 60_001 {
			t.Errorf("%s was not edited as shown", name)
		}
	}

	before := snapshot(t, out)
	for _, filter := range []string{"map_values(. + 1)", "with_entries(select(.value > 5000))"} {
		if msg := refusedEdit(t, tool, "two.json", `.f1 = 1 | .f59998 = 1 | `+filter); !strings.Contains(msg, "too large to show") || !strings.Contains(msg, "repeated lines") {
			t.Errorf("%s: %s", filter, msg)
		}
	}
	sameTree(t, "a change too large to show", before, snapshot(t, out))
}

func TestJQEditHasASizeLimitOfItsOwn(t *testing.T) {
	_, out, _ := jqEditSandbox(t)
	roots := openRoots(t, out)
	var tool *JQEdit
	var whole *WriteFile
	for _, b := range Builtins(Env{Writable: roots, MaxWriteBytes: 256 << 10}) {
		switch b := b.(type) {
		case *JQEdit:
			tool = b
		case *WriteFile:
			whole = b
		}
	}
	sized := func(n int) string { return `{"n":1,"s":"` + strings.Repeat("x", n-len(`{"n":1,"s":""}`)) + `"}` }
	path := filepath.Join(out, "big.json")

	write(t, path, sized(1<<20))
	confirmEdit(t, tool, "big.json", ".n = 2")
	if got := readBack(t, path); len(got) != 1<<20 || !strings.HasPrefix(got, `{"n":2,`) {
		t.Errorf("the 1 MB file is %d bytes, starting %.20q", len(got), got)
	}
	if _, err := whole.Run(t.Context(), args(t, map[string]any{"path": "big.json", "content": "{}"})); !errors.Is(err, ErrRefused) {
		t.Errorf("write_file replaced a file over its limit: %v", err)
	}

	write(t, path, sized(8<<20))
	confirmEdit(t, tool, "big.json", ".n = 2")
	if msg := refusedEdit(t, tool, "big.json", ".n = 10"); !strings.Contains(msg, "8 MB") {
		t.Errorf("a result over the limit: %.300s", msg)
	}
	write(t, path, sized(8<<20+1))
	if msg := refusedEdit(t, tool, "big.json", ".n = 2"); !strings.Contains(msg, "8 MB") {
		t.Errorf("a file over the limit: %.300s", msg)
	}
	if got := readBack(t, path); got != sized(8<<20+1) {
		t.Error("the file over the limit changed")
	}
}

func TestJQEditBoundsTheIndentedFormOfDeepNesting(t *testing.T) {
	deep := strings.Repeat("[", 9000) + strings.Repeat("0,", 200_000) + "0" + strings.Repeat("]", 9000)
	if _, err := readJSONText([]byte(deep)); err == nil || !strings.Contains(err.Error(), "too deeply") {
		t.Errorf("err = %v, want a refusal of the nesting", err)
	}
}

func TestDiffOfEditsFarApartIsShort(t *testing.T) {
	var a, b []string
	for i := range 50_000 {
		line := fmt.Sprintf("%d\n", i%7)
		a, b = append(a, line), append(b, line)
	}
	a[3], b[3], b[49_990] = "old\n", "new\n", "other\n"
	b = append(b[:20_000], append([]string{"inserted\n"}, b[20_000:]...)...)
	ops := diffLines(a, b)
	var gotA, gotB []string
	changed := 0
	for _, op := range ops {
		if op.kind != ' ' {
			changed++
		}
		if op.kind != '+' {
			gotA = append(gotA, op.line)
		}
		if op.kind != '-' {
			gotB = append(gotB, op.line)
		}
	}
	if changed != 5 {
		t.Errorf("changed lines = %d, want 5", changed)
	}
	if strings.Join(gotA, "") != strings.Join(a, "") || strings.Join(gotB, "") != strings.Join(b, "") {
		t.Error("the diff does not reproduce both texts")
	}
	if n := strings.Count(renderDiff("f", "f", ops), "@@ -"); n != 3 {
		t.Errorf("hunks = %d, want 3", n)
	}
}
