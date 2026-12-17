package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testEnv returns an Env whose config home is a fresh temp dir, and the path
// the settings file goes at.
func testEnv(t *testing.T) (Env, string) {
	t.Helper()
	env := Env{Home: "/home/u", Dir: "/work", XDGConfigHome: t.TempDir()}
	return env, Path(env)
}

func writeSettings(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPathFollowsXDGConfigHome(t *testing.T) {
	if got := Path(Env{Home: "/home/u"}); got != "/home/u/.config/angreal/settings.toml" {
		t.Errorf("Path without XDG_CONFIG_HOME = %q", got)
	}
	if got := Path(Env{Home: "/home/u", XDGConfigHome: "/cfg"}); got != "/cfg/angreal/settings.toml" {
		t.Errorf("Path with XDG_CONFIG_HOME = %q", got)
	}
}

func TestNoFileMeansBuiltInDefaults(t *testing.T) {
	env, _ := testEnv(t)
	s, from, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if from != "" {
		t.Errorf("read from %q, want the defaults", from)
	}
	if strings.Join(s.Tools.Enabled, ",") != "read_file,list_dir" {
		t.Errorf("default tools = %v", s.Tools.Enabled)
	}
	if len(s.Paths.Readable) != 1 || s.Paths.Readable[0] != "/work" {
		t.Errorf("default readable = %v, want only the startup directory", s.Paths.Readable)
	}
	if len(s.Paths.Writable) != 0 {
		t.Errorf("default writable = %v, want none", s.Paths.Writable)
	}
	if s.LogFile != "/home/u/.local/state/angreal/audit.jsonl" {
		t.Errorf("log file = %q", s.LogFile)
	}
}

func TestFileOverridesDefaultsAndResolvesPaths(t *testing.T) {
	env, path := testEnv(t)
	env.XDGStateHome = "/state"
	writeSettings(t, path, `
model = "other"
[paths]
readable = ["~/notes", "/abs/dir", "sub/../other"]
[tools]
enabled = ["read_file"]
`)
	s, from, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if from != path {
		t.Errorf("read from %q, want %q", from, path)
	}
	want := []string{"/home/u/notes", "/abs/dir", "/work/other"}
	if strings.Join(s.Paths.Readable, ",") != strings.Join(want, ",") {
		t.Errorf("readable = %v, want %v: a file's list replaces the default, it does not extend it", s.Paths.Readable, want)
	}
	if strings.Join(s.Tools.Enabled, ",") != "read_file" {
		t.Errorf("enabled = %v", s.Tools.Enabled)
	}
	if s.Model != "other" || s.Limits.MaxSteps != 20 || s.Backend.URL != "http://localhost:11434" {
		t.Errorf("unset keys did not keep their defaults: %+v", s)
	}
	if s.LogFile != "/state/angreal/audit.jsonl" {
		t.Errorf("log file = %q", s.LogFile)
	}
}

func TestUnknownKeyIsRefusedByName(t *testing.T) {
	env, path := testEnv(t)
	writeSettings(t, path, `
model = "m"
[paths]
writeable = ["/tmp"]
`)
	_, _, err := Load(env)
	if err == nil {
		t.Fatal("a misspelled key must not be ignored")
	}
	if !strings.Contains(err.Error(), `"paths.writeable"`) || !strings.Contains(err.Error(), "line 4") {
		t.Errorf("error does not name the key and line: %v", err)
	}
}

func TestInvalidSettingsAreRefused(t *testing.T) {
	cases := map[string]string{
		"empty model":       `model = ""`,
		"other backend":     "[backend]\nkind = \"openai\"",
		"bad url":           "[backend]\nurl = \"localhost:11434\"",
		"zero steps":        "[limits]\nmax_steps = 0",
		"negative read cap": "[limits]\nmax_read_bytes = -1",
		"other user's home": "[paths]\nreadable = [\"~bob/x\"]",
		"empty path":        "[paths]\nwritable = [\"\"]",
		"wrong type":        "model = 3",
		"broken toml":       "model = ",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			env, path := testEnv(t)
			writeSettings(t, path, body)
			if _, _, err := Load(env); err == nil {
				t.Fatalf("settings %q loaded, want an error", body)
			}
		})
	}
}

func TestUnreadableSettingsFileIsAnErrorNotDefaults(t *testing.T) {
	env, path := testEnv(t)
	if err := os.MkdirAll(path, 0o700); err != nil { // a directory where the file should be
		t.Fatal(err)
	}
	if _, _, err := Load(env); err == nil {
		t.Fatal("a settings path that cannot be read must not fall back to the defaults")
	}
}
