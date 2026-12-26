package terangreal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// These tests run the real jq: CI installs it, and a missing jq fails them
// rather than skipping them.

// jqSandbox is sandbox plus JSON fixtures:
//
//	<tmp>/root/data.json         {"name":"inside","items":[1,2,3]}
//	<tmp>/root/link.json  -> <tmp>/secret/data.json
//	<tmp>/secret/data.json       {"secret":"TOP SECRET JSON"}
//	<tmp>/secret/m.jq            def leak: "TOP SECRET MODULE";
func jqSandbox(t *testing.T) (root, secret string) {
	t.Helper()
	root, secret = sandbox(t)
	write(t, filepath.Join(root, "data.json"), `{"name":"inside","items":[1,2,3]}`)
	write(t, filepath.Join(secret, "data.json"), `{"secret":"TOP SECRET JSON"}`)
	write(t, filepath.Join(secret, "m.jq"), `def leak: "TOP SECRET MODULE";`)
	if err := os.Symlink(filepath.Join(secret, "data.json"), filepath.Join(root, "link.json")); err != nil {
		t.Fatal(err)
	}
	return root, secret
}

func newJQ(t *testing.T, root string) *JQRead {
	t.Helper()
	return &JQRead{Roots: openRoots(t, root), MaxOutputBytes: 32 << 10}
}

func runJQ(t *testing.T, tool *JQRead, path, filter string) (string, error) {
	t.Helper()
	return tool.Run(t.Context(), args(t, map[string]any{"path": path, "filter": filter}))
}

func TestJQRunsAFilterOnAFileInsideTheRoots(t *testing.T) {
	root, _ := jqSandbox(t)
	tool := newJQ(t, root)

	got, err := runJQ(t, tool, "data.json", ".name")
	if err != nil || strings.TrimSpace(got) != `"inside"` {
		t.Fatalf("relative path = %q, %v", got, err)
	}
	got, err = runJQ(t, tool, filepath.Join(root, "sub", "..", "data.json"), ".items | add")
	if err != nil || strings.TrimSpace(got) != "6" {
		t.Fatalf("absolute path inside the root = %q, %v", got, err)
	}
}

func TestJQRefusesPathsOutsideTheRoots(t *testing.T) {
	root, secret := jqSandbox(t)
	tool := newJQ(t, root)

	escapes := map[string]string{
		"dot-dot":                    "../secret/data.json",
		"absolute outside":           filepath.Join(secret, "data.json"),
		"through a symlinked dir":    "escape/data.json",
		"symlink to a file outside":  "link.json",
		"dot-dot after a subfolder":  "sub/../../secret/data.json",
		"absolute through a symlink": filepath.Join(root, "escape", "data.json"),
	}
	for name, path := range escapes {
		t.Run(name, func(t *testing.T) {
			got, err := runJQ(t, tool, path, ".")
			if err == nil {
				t.Fatalf("%s: expected a refusal, got %q", path, got)
			}
			if strings.Contains(got+err.Error(), "TOP SECRET") {
				t.Fatalf("%s: data from outside the roots came back: %q, %v", path, got, err)
			}
		})
	}
}

func TestJQFilterReadsNothingButTheNamedFile(t *testing.T) {
	root, secret := jqSandbox(t)
	write(t, filepath.Join(root, "two.json"), `{"n":1} {"n":2}`)
	// A module beside the file and in the root, which a default search path
	// relative to the input or the working directory would find.
	write(t, filepath.Join(root, "m.jq"), `def leak: "TOP SECRET MODULE";`)
	tool := newJQ(t, root)

	// input and inputs read the named file's own later values, and nothing else.
	got, err := runJQ(t, tool, "two.json", "[., inputs] | map(.n)")
	if err != nil || strings.TrimSpace(got) != "[1,2]" {
		t.Fatalf("inputs over the named file = %q, %v", got, err)
	}

	reaches := map[string]string{
		"import data with a search key":   `import "data" as $d {search: "` + secret + `"}; $d`,
		"include module with search key":  `include "m" {search: "` + secret + `"}; leak`,
		"import module with search key":   `import "m" as m {search: "` + secret + `"}; m::leak`,
		"include from the default path":   `include "m"; leak`,
		"import data from the root":       `import "data" as $d; $d`,
		"absolute include":                `include "` + filepath.Join(secret, "m") + `"; leak`,
		"after leading whitespace":        "\n\t  include \"m\" {search: \"" + secret + "\"}; leak",
		"after a comment":                 "# note\ninclude \"m\" {search: \"" + secret + "\"}; leak",
		"after a backslash comment":       "# note \\\ninclude \"m\" {search: \"" + secret + "\"}; leak",
		"after a module directive":        `module {}; include "m" {search: "` + secret + `"}; leak`,
		"search list in an array":         `import "data" as $d {search: ["` + secret + `"]}; $d`,
		"search with a relative path":     `import "data" as $d {search: "../secret"}; $d`,
		"input_filename is no handle":     `input_filename`,
		"no file through get_search_list": `get_search_list`,
	}
	for name, filter := range reaches {
		t.Run(name, func(t *testing.T) {
			got, err := runJQ(t, tool, "data.json", filter)
			msg := got
			if err != nil {
				msg += err.Error()
			}
			if strings.Contains(msg, "TOP SECRET") {
				t.Fatalf("the filter reached a file other than the named one: %q", msg)
			}
			if strings.Contains(msg, root) || strings.Contains(msg, secret) {
				if !strings.Contains(filter, root) && !strings.Contains(filter, secret) {
					t.Fatalf("the filter learned a path on the machine: %q", msg)
				}
			}
		})
	}
}

func TestJQLoadsNothingFromTheHarnessHome(t *testing.T) {
	root, _ := jqSandbox(t)
	tool := newJQ(t, root)

	// jq sources ~/.jq when it is a file, through a search key of its own.
	fileHome := t.TempDir()
	write(t, filepath.Join(fileHome, ".jq"), `def leak: "TOP SECRET HOME FILE";`)
	t.Setenv("HOME", fileHome)
	got, err := runJQ(t, tool, "data.json", "leak")
	if err == nil || strings.Contains(got+err.Error(), "TOP SECRET") {
		t.Fatalf("a ~/.jq file reached the filter: %q, %v", got, err)
	}

	// modulemeta looks a module up by name without any directive.
	dirHome := t.TempDir()
	if err := os.Mkdir(filepath.Join(dirHome, ".jq"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dirHome, ".jq", "m.jq"), `module {secret: "TOP SECRET MODULE META"}; def leak: 1;`)
	t.Setenv("HOME", dirHome)
	for _, filter := range []string{`"m" | modulemeta`, `"data" | modulemeta`} {
		got, err := runJQ(t, tool, "data.json", filter)
		msg := got
		if err != nil {
			msg += err.Error()
		}
		if strings.Contains(msg, "TOP SECRET") {
			t.Fatalf("%s reached a module outside the named file: %q", filter, msg)
		}
	}
}

func TestJQKeepsItsErrorPastDebugOutput(t *testing.T) {
	root, _ := jqSandbox(t)
	tool := newJQ(t, root)

	got, err := runJQ(t, tool, "data.json", `[range(2000) | debug] | error("the real failure")`)
	if err == nil || !strings.Contains(err.Error(), "the real failure") {
		t.Fatalf("an error after much debug output = %q, %v", got, err)
	}
}

func TestJQKeysNamedLikeDirectivesStillWork(t *testing.T) {
	root, _ := jqSandbox(t)
	write(t, filepath.Join(root, "tsconfig.json"), `{"include":["src"],"import":1,"module":"esnext"}`)
	tool := newJQ(t, root)

	got, err := runJQ(t, tool, "tsconfig.json", `.include, .import, .module`)
	if err != nil || strings.Join(strings.Fields(got), " ") != `["src"] 1 "esnext"` {
		t.Fatalf("keys named import, include and module = %q, %v", got, err)
	}
}

func TestJQSeesNoneOfTheHarnessEnvironment(t *testing.T) {
	root, _ := jqSandbox(t)
	t.Setenv("ANGREAL_TEST_CREDENTIAL", "s3cr3t-credential-value")
	tool := newJQ(t, root)

	for _, filter := range []string{"$ENV", "env"} {
		got, err := runJQ(t, tool, "data.json", filter)
		if err != nil {
			t.Fatalf("%s: %v", filter, err)
		}
		var seen map[string]string
		if err := json.Unmarshal([]byte(got), &seen); err != nil {
			t.Fatalf("%s: not an object: %q", filter, got)
		}
		for k, v := range seen {
			if hv, ok := os.LookupEnv(k); ok && hv == v {
				t.Errorf("%s: jq sees the harness's %s=%q", filter, k, v)
			}
		}
		if strings.Contains(got, "s3cr3t-credential-value") {
			t.Errorf("%s: the credential reached jq: %q", filter, got)
		}
	}
}

func TestJQFilterIsNeverAnOptionNorShell(t *testing.T) {
	root, _ := jqSandbox(t)
	write(t, filepath.Join(root, "num.json"), `{"a":2}`)
	tool := newJQ(t, root)

	got, err := runJQ(t, tool, "num.json", "-.a")
	if err != nil || strings.TrimSpace(got) != "-2" {
		t.Fatalf("a filter starting with '-' = %q, %v", got, err)
	}
	// Taken as options, -n would make jq print null and --rawfile would ask
	// for a file to read; as filters each is a call to an undefined function.
	for _, filter := range []string{"-n", "--rawfile"} {
		got, err = runJQ(t, tool, "num.json", filter)
		if err == nil || !strings.Contains(err.Error(), "is not defined") {
			t.Fatalf("a filter spelled like an option, %s = %q, %v", filter, got, err)
		}
	}

	// The marker is an absolute path, so a shell would create it wherever it
	// ran, including jq's own temporary working directory.
	marker := filepath.Join(t.TempDir(), "pwned")
	for _, filter := range []string{
		`"$(touch ` + marker + `)"`, "\"`touch " + marker + "`\"", `"x"; touch ` + marker, `"x" | touch ` + marker,
	} {
		_, _ = runJQ(t, tool, "num.json", filter)
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("filter %q ran a shell command", filter)
		}
	}
	got, err = runJQ(t, tool, "num.json", `"$(touch pwned); `+"`id`"+` | ls"`)
	if err != nil || strings.TrimSpace(got) != `"$(touch pwned); `+"`id`"+` | ls"` {
		t.Fatalf("shell characters in a string = %q, %v", got, err)
	}
}

func TestJQStopsAFilterThatNeverEnds(t *testing.T) {
	root, _ := jqSandbox(t)
	tool := newJQ(t, root)
	tool.Timeout = 500 * time.Millisecond

	write(t, filepath.Join(root, "large.json"), strings.Repeat("{\"n\":1}\n", 200_000))
	for _, path := range []string{"data.json", "large.json"} {
		start := time.Now()
		got, err := runJQ(t, tool, path, "repeat(.) | empty")
		if err == nil || !strings.Contains(err.Error(), "time limit") {
			t.Fatalf("%s: a filter that never ends = %q, %v", path, got, err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("%s: stopping it took %s", path, took)
		}
	}

	// The session carries on: the next call runs normally.
	got, err := runJQ(t, tool, "data.json", ".name")
	if err != nil || strings.TrimSpace(got) != `"inside"` {
		t.Fatalf("the call after a timeout = %q, %v", got, err)
	}
}

func TestJQCutsOutputAtTheCap(t *testing.T) {
	root, _ := jqSandbox(t)
	tool := newJQ(t, root)
	tool.MaxOutputBytes = 300

	for _, filter := range []string{"range(100000)", "repeat(.)"} {
		start := time.Now()
		got, err := runJQ(t, tool, "data.json", filter)
		if err != nil {
			t.Fatalf("%s: %v", filter, err)
		}
		if len(got) > tool.MaxOutputBytes {
			t.Fatalf("%s: %d bytes, over the %d cap", filter, len(got), tool.MaxOutputBytes)
		}
		if !strings.Contains(got, "cut short") {
			t.Fatalf("%s: the result does not say it was cut short: %q", filter, got)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("%s: stopping it took %s", filter, took)
		}
	}
}

func TestJQRefusesAFileOver64MB(t *testing.T) {
	root, _ := jqSandbox(t)
	big := filepath.Join(root, "big.json")
	write(t, big, "")
	if err := os.Truncate(big, 64<<20+1); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	marker := filepath.Join(outside, "ran")
	fake := filepath.Join(outside, "fake-jq")
	write(t, fake, "#!/bin/sh\ntouch '"+marker+"'\n")
	if err := os.Chmod(fake, 0o700); err != nil {
		t.Fatal(err)
	}
	tool := newJQ(t, root)
	tool.Binary = fake

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := runJQ(t, tool, "big.json", "length")
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatalf("a file one byte over 64 MB = %q, want a refusal", got)
	}
	if !strings.Contains(err.Error(), "64 MB") || strings.Contains(err.Error(), "max_read_bytes") {
		t.Errorf("the refusal is %q, want it to give 64 MB and not name max_read_bytes", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("jq was run on a file over 64 MB")
	}
	if n := after.TotalAlloc - before.TotalAlloc; n >= 1<<20 {
		t.Errorf("refusing the file allocated %d bytes, so it was loaded", n)
	}

	if err := os.Truncate(big, 64<<20); err != nil {
		t.Fatal(err)
	}
	data, err := tool.readInput("big.json")
	if err != nil || len(data) != 64<<20 {
		t.Errorf("a file of exactly 64 MB = %d bytes, %v; want it read whole", len(data), err)
	}
}

func TestJQDefaultTimeLimitIsTenSeconds(t *testing.T) {
	for _, tool := range Builtins(Env{}) {
		if jq, ok := tool.(*JQRead); ok {
			if got := jqTimeout(jq.Timeout); got != 10*time.Second {
				t.Fatalf("the time limit is %s, want 10s", got)
			}
			return
		}
	}
	t.Fatal("jq_read is not among the built-in tools")
}

func TestJQReportsItsOwnErrors(t *testing.T) {
	root, _ := jqSandbox(t)
	write(t, filepath.Join(root, "broken.json"), `{"a": 1,`)
	tool := newJQ(t, root)

	got, err := runJQ(t, tool, "data.json", ".[")
	if err == nil || !strings.Contains(err.Error(), "compile error") {
		t.Fatalf("a filter jq rejects = %q, %v", got, err)
	}
	got, err = runJQ(t, tool, "broken.json", ".")
	if err == nil || !strings.Contains(err.Error(), "parse error") {
		t.Fatalf("a file that is not valid JSON = %q, %v", got, err)
	}
	got, err = runJQ(t, tool, "data.json", `error("custom failure")`)
	if err == nil || !strings.Contains(err.Error(), "custom failure") {
		t.Fatalf("a filter that raises an error = %q, %v", got, err)
	}
}

func TestJQMissingBinaryIsAToolError(t *testing.T) {
	root, _ := jqSandbox(t)
	tool := newJQ(t, root)
	tool.Binary = "angreal-test-no-such-jq"

	got, err := runJQ(t, tool, "data.json", ".")
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("a missing jq = %q, %v", got, err)
	}
}

func TestJQSaysWhenThereIsNoOutput(t *testing.T) {
	root, _ := jqSandbox(t)
	tool := newJQ(t, root)

	got, err := runJQ(t, tool, "data.json", "empty")
	if err != nil || !strings.Contains(got, "no output") {
		t.Fatalf("a filter with no output = %q, %v", got, err)
	}
}

func TestJQRejectsBadInput(t *testing.T) {
	root, _ := jqSandbox(t)
	tool := newJQ(t, root)

	bad := map[string]json.RawMessage{
		"no filter":     args(t, map[string]any{"path": "data.json"}),
		"blank filter":  args(t, map[string]any{"path": "data.json", "filter": "  "}),
		"no path":       args(t, map[string]any{"filter": "."}),
		"unknown field": args(t, map[string]any{"path": "data.json", "filter": ".", "raw": true}),
		"a directory":   args(t, map[string]any{"path": "sub", "filter": "."}),
	}
	for name, a := range bad {
		if got, err := tool.Run(t.Context(), a); err == nil {
			t.Errorf("%s: expected an error, got %q", name, got)
		}
	}
}
