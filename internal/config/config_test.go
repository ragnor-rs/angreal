package config

import (
	"os"
	"path/filepath"
	"slices"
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
	if strings.Join(s.Tools.Enabled, ",") != "read_file,list_dir,search_files,jq_read" {
		t.Errorf("default tools = %v", s.Tools.Enabled)
	}
	if !strings.Contains(s.SystemPrompt, "read parts of JSON files with jq filters") || strings.Contains(s.SystemPrompt, "edit") {
		t.Errorf("default prompt = %q, want it to offer reading JSON files and no editing", s.SystemPrompt)
	}
	if len(s.Paths.Readable) != 1 || s.Paths.Readable[0] != "/work" {
		t.Errorf("default readable = %v, want only the startup directory", s.Paths.Readable)
	}
	if len(s.Paths.Writable) != 0 {
		t.Errorf("default writable = %v, want none", s.Paths.Writable)
	}
	if s.Limits.MaxWriteBytes != 256<<10 {
		t.Errorf("default write cap = %d, want 262144", s.Limits.MaxWriteBytes)
	}
	if s.LogFile != "/home/u/.local/state/angreal/audit.jsonl" {
		t.Errorf("log file = %q", s.LogFile)
	}
	if s.Limits.TokenBudget != 32768 {
		t.Errorf("default token budget = %d, want 32768", s.Limits.TokenBudget)
	}
	if s.Limits.MaxFetchBytes != 2<<20 {
		t.Errorf("default fetch cap = %d, want 2 MiB", s.Limits.MaxFetchBytes)
	}
}

func TestFetchCapIsASetting(t *testing.T) {
	env, path := testEnv(t)
	writeSettings(t, path, "[limits]\nmax_fetch_bytes = 65536")
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if s.Limits.MaxFetchBytes != 65536 {
		t.Errorf("fetch cap = %d, want the 65536 the file states", s.Limits.MaxFetchBytes)
	}
}

func TestTokenBudgetIsASetting(t *testing.T) {
	env, path := testEnv(t)
	writeSettings(t, path, "[limits]\ntoken_budget = 65536")
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if s.Limits.TokenBudget != 65536 {
		t.Errorf("token budget = %d, want the 65536 the file states", s.Limits.TokenBudget)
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
	if s.Model != "other" || s.Limits.MaxSteps != 20 || s.Backend.URL != "http://127.0.0.1:8080/v1" || s.Backend.TopK != 20 {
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

func TestInvalidSettingsAreRefusedNamingTheEntry(t *testing.T) {
	cases := map[string]struct{ body, names string }{
		"backend kind":                {"[backend]\nkind = \"ollama\"", "backend.kind"},
		"zero max tokens":             {"[backend]\nmax_tokens = 0", "backend.max_tokens"},
		"hot temperature":             {"[backend]\ntemperature = 3.0", "backend.temperature"},
		"zero top_p":                  {"[backend]\ntop_p = 0.0", "backend.top_p"},
		"negative top_k":              {"[backend]\ntop_k = -1", "backend.top_k"},
		"bad url":                     {"[backend]\nurl = \"localhost:11434\"", "backend.url"},
		"zero steps":                  {"[limits]\nmax_steps = 0", "limits.max_steps"},
		"negative read cap":           {"[limits]\nmax_read_bytes = -1", "limits.max_read_bytes"},
		"zero write cap":              {"[limits]\nmax_write_bytes = 0", "limits.max_write_bytes"},
		"zero fetch cap":              {"[limits]\nmax_fetch_bytes = 0", "limits.max_fetch_bytes"},
		"output cap too low":          {"[limits]\nmax_tool_output_bytes = 10", "limits.max_tool_output_bytes"},
		"~user home":                  {"[paths]\nreadable = [\"~bob/x\"]", "paths.readable"},
		"other user's home":           {"[paths]\nreadable = [\"/home/bob\"]", "paths.readable"},
		"inside another home":         {"[paths]\nwritable = [\"/home/bob/docs\"]", "paths.writable"},
		"all homes":                   {"[paths]\nreadable = [\"/home\"]", "paths.readable"},
		"filesystem root":             {"[paths]\nreadable = [\"/\"]", "paths.readable"},
		"empty readable root":         {"[paths]\nreadable = [\"\"]", "paths.readable"},
		"empty writable root":         {"[paths]\nwritable = [\"\"]", "paths.writable"},
		"reasoning effort":            {"[backend]\nreasoning_effort = \"medium\"", "backend.reasoning_effort must be one of xhigh, high, low, off"},
		"reasoning display":           {"[display]\nreasoning = \"shown\"", "display.reasoning must be one of dimmed, hidden"},
		"empty display":               {"[display]\nreasoning = \"\"", "display.reasoning"},
		"wrong type":                  {"model = 3", "line 1"},
		"zero token budget":           {"[limits]\ntoken_budget = 0", "limits.token_budget must be positive"},
		"negative budget":             {"[limits]\ntoken_budget = -1", "limits.token_budget must be positive"},
		"fractional budget":           {"[limits]\ntoken_budget = 1.5", `"limits.token_budget"`},
		"text budget":                 {"[limits]\ntoken_budget = \"32768\"", `"limits.token_budget"`},
		"broken toml":                 {"model = ", "line 1"},
		"web search without address":  {"[tools]\nenabled = [\"web_search\"]", "web_search.url"},
		"web search address scheme":   {"[web_search]\nurl = \"127.0.0.1:8888\"", "web_search.url"},
		"web search address query":    {"[web_search]\nurl = \"http://127.0.0.1:8888/?q=x\"", "web_search.url"},
		"web search address no host":  {"[web_search]\nurl = \"http:///searxng\"", "web_search.url"},
		"web search address password": {"[web_search]\nurl = \"http://u:secret@127.0.0.1:8888\"", "web_search.url must not carry a user name or password"},
		"transcripts typo":            {"[transcripts]\nenable = false", `"transcripts.enable"`},
		"transcripts as text":         {"[transcripts]\nenabled = \"no\"", `"transcripts.enabled"`},
		"transcripts as bool":         {"transcripts = false", `"transcripts"`},
		"derived dir key":             {"TranscriptDir = \"/tmp\"", `"TranscriptDir"`},
		"zero kept turns":             {"[compaction]\nkeep_turns = 0", "compaction.keep_turns must be a positive whole number"},
		"negative kept turns":         {"[compaction]\nkeep_turns = -1", "compaction.keep_turns must be a positive whole number"},
		"fractional kept turns":       {"[compaction]\nkeep_turns = 2.5", `"compaction.keep_turns"`},
		"kept turns as text":          {"[compaction]\nkeep_turns = \"4\"", `"compaction.keep_turns"`},
		"kept turns as bool":          {"[compaction]\nkeep_turns = true", `"compaction.keep_turns"`},
		"markdown typo":               {"[display]\nmarkdwon = false", `"display.markdwon"`},
		"markdown as text":            {"[display]\nmarkdown = \"no\"", `"display.markdown"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			env, path := testEnv(t)
			writeSettings(t, path, c.body)
			_, _, err := Load(env)
			if err == nil {
				t.Fatalf("settings %q loaded, want an error", c.body)
			}
			if !strings.Contains(err.Error(), c.names) {
				t.Errorf("error %q does not name %q", err, c.names)
			}
		})
	}
}

func TestKeptTurnsDefaultAndSetting(t *testing.T) {
	env, path := testEnv(t)
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if s.Compaction.KeepTurns != 4 {
		t.Errorf("default compaction.keep_turns = %d, want 4", s.Compaction.KeepTurns)
	}
	writeSettings(t, path, "[compaction]\nkeep_turns = 2")
	if s, _, err = Load(env); err != nil {
		t.Fatal(err)
	}
	if s.Compaction.KeepTurns != 2 {
		t.Errorf("compaction.keep_turns = %d, want the file's 2", s.Compaction.KeepTurns)
	}
}

func TestOwnHomeIsAllowed(t *testing.T) {
	env, path := testEnv(t)
	writeSettings(t, path, "[paths]\nreadable = [\"~\", \"/home/u/notes\"]")
	if _, _, err := Load(env); err != nil {
		t.Fatalf("the user's own home must be allowed: %v", err)
	}
}

func TestSymlinkIntoAnotherHomeIsRefused(t *testing.T) {
	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	for _, d := range []string{filepath.Join(homes, "u"), filepath.Join(homes, "bob")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(tmp, "innocent")
	if err := os.Symlink(filepath.Join(homes, "bob"), link); err != nil {
		t.Fatal(err)
	}
	env := Env{Home: filepath.Join(homes, "u"), Dir: tmp, XDGConfigHome: filepath.Join(tmp, "cfg")}
	writeSettings(t, Path(env), "[paths]\nreadable = [\"innocent\"]")
	if _, _, err := Load(env); err == nil || !strings.Contains(err.Error(), "another user's home") {
		t.Fatalf("err = %v, want a refusal of the symlinked home", err)
	}
}

func TestPartialFileKeepsTheOtherDefaults(t *testing.T) {
	env, path := testEnv(t)
	writeSettings(t, path, "model = \"only-the-model\"\n[tools.permissions]\nlist_dir = \"confirm\"")
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(s.Tools.Enabled, ",") != "read_file,list_dir,search_files,jq_read" {
		t.Errorf("enabled = %v, want the default tools kept", s.Tools.Enabled)
	}
	if len(s.Paths.Readable) != 1 || s.Paths.Readable[0] != "/work" {
		t.Errorf("readable = %v, want the default root kept", s.Paths.Readable)
	}
	if s.Tools.Permissions["list_dir"] != "confirm" {
		t.Errorf("permissions = %v", s.Tools.Permissions)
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

func TestMarkdownSetting(t *testing.T) {
	env, _ := testEnv(t)
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Display.Markdown {
		t.Error("defaults: display.markdown is off, want on")
	}
	env, path := testEnv(t)
	writeSettings(t, path, "[display]\nmarkdown = false\n")
	s, _, err = Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if s.Display.Markdown {
		t.Error("markdown = false loaded as on")
	}
}

func TestReasoningSettings(t *testing.T) {
	env, _ := testEnv(t)
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if s.Display.Reasoning != "dimmed" || s.Backend.ReasoningEffort != "" {
		t.Errorf("defaults: display %q, effort %q; want dimmed and none (the server's default)", s.Display.Reasoning, s.Backend.ReasoningEffort)
	}

	for _, effort := range []string{"xhigh", "high", "low", "off"} {
		for _, display := range []string{"dimmed", "hidden"} {
			env, path := testEnv(t)
			writeSettings(t, path, "[backend]\nreasoning_effort = \""+effort+"\"\n[display]\nreasoning = \""+display+"\"\n")
			s, _, err := Load(env)
			if err != nil {
				t.Fatalf("effort %q, display %q refused: %v", effort, display, err)
			}
			if s.Backend.ReasoningEffort != effort || s.Display.Reasoning != display {
				t.Errorf("loaded effort %q, display %q; want %q, %q", s.Backend.ReasoningEffort, s.Display.Reasoning, effort, display)
			}
		}
	}
}

func TestGPUWiredLimitMinimum(t *testing.T) {
	env, _ := testEnv(t)
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if s.Backend.MinGPUWiredLimitMB != nil {
		t.Errorf("default minimum = %d, want none", *s.Backend.MinGPUWiredLimitMB)
	}

	env, path := testEnv(t)
	writeSettings(t, path, "[backend]\nmin_gpu_wired_limit_mb = 42000\n")
	if s, _, err = Load(env); err != nil {
		t.Fatal(err)
	}
	if m := s.Backend.MinGPUWiredLimitMB; m == nil || *m != 42000 {
		t.Errorf("minimum = %v, want 42000", m)
	}

	for _, value := range []string{"0", "-1", "4.5", `"42000"`, "true"} {
		env, path := testEnv(t)
		writeSettings(t, path, "[backend]\nmin_gpu_wired_limit_mb = "+value+"\n")
		_, _, err := Load(env)
		if err == nil {
			t.Errorf("minimum %s loaded, want an error", value)
			continue
		}
		if !strings.Contains(err.Error(), "backend.min_gpu_wired_limit_mb") {
			t.Errorf("minimum %s: error %q does not name the key", value, err)
		}
	}
}

func TestWebSearchAddress(t *testing.T) {
	env, path := testEnv(t)
	writeSettings(t, path, "[web_search]\nurl = \"http://127.0.0.1:8888\"\n[tools]\nenabled = [\"read_file\", \"web_search\"]")
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if s.WebSearch.URL != "http://127.0.0.1:8888" {
		t.Errorf("web_search.url = %q", s.WebSearch.URL)
	}

	// An address with the tool left off is kept and refused nothing.
	env, path = testEnv(t)
	writeSettings(t, path, "[web_search]\nurl = \"http://127.0.0.1:8888\"")
	if _, _, err := Load(env); err != nil {
		t.Errorf("an address without the tool enabled: %v", err)
	}

	if d := Defaults(); slices.Contains(d.Tools.Enabled, "web_search") || d.WebSearch.URL != "" {
		t.Errorf("the defaults must not search the web: %+v, %q", d.Tools.Enabled, d.WebSearch.URL)
	}
}

// promptEnv returns an Env whose home and working directory are real temp
// folders, so a prompt file can be named relative to either. The working
// directory is inside the home, as the default readable root must be.
func promptEnv(t *testing.T) (Env, string) {
	t.Helper()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	env := Env{Home: home, Dir: filepath.Join(home, "work"), XDGConfigHome: filepath.Join(tmp, "cfg")}
	if err := os.MkdirAll(env.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return env, Path(env)
}

func TestSystemPromptFileIsThePrompt(t *testing.T) {
	env, path := promptEnv(t)
	prompt := filepath.Join(env.Home, "prompts", "critic.md")
	writeSettings(t, prompt, "You are a careful critic.\n")
	writeSettings(t, path, "system_prompt_file = \"~/prompts/critic.md\"\n")
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if s.SystemPrompt != "You are a careful critic.\n" {
		t.Errorf("system prompt = %q, want the file's text, not the built-in default", s.SystemPrompt)
	}
	if s.SystemPromptFile != prompt {
		t.Errorf("prompt file = %q, want %q", s.SystemPromptFile, prompt)
	}
}

func TestSystemPromptFileResolvesLikeOtherPaths(t *testing.T) {
	env, path := promptEnv(t)
	writeSettings(t, filepath.Join(env.Dir, "p", "local.md"), "local prompt")
	writeSettings(t, path, "system_prompt_file = \"p/../p/local.md\"\n")
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(env.Dir, "p", "local.md"); s.SystemPromptFile != want || s.SystemPrompt != "local prompt" {
		t.Errorf("prompt file %q, prompt %q; want %q taken from the startup folder", s.SystemPromptFile, s.SystemPrompt, want)
	}

	for _, bad := range []string{`"~bob/p.md"`, `""`} {
		writeSettings(t, path, "system_prompt_file = "+bad+"\n")
		if _, _, err := Load(env); err == nil || !strings.Contains(err.Error(), "system_prompt_file") {
			t.Errorf("system_prompt_file = %s: err = %v, want a refusal naming system_prompt_file", bad, err)
		}
	}
}

func TestInlineAndFilePromptTogetherAreRefused(t *testing.T) {
	env, path := promptEnv(t)
	writeSettings(t, filepath.Join(env.Dir, "p.md"), "from file")
	for _, inline := range []string{`"inline"`, `""`} {
		writeSettings(t, path, "system_prompt = "+inline+"\nsystem_prompt_file = \"p.md\"\n")
		_, _, err := Load(env)
		if err == nil {
			t.Fatalf("system_prompt = %s with system_prompt_file loaded, want a refusal", inline)
		}
		if !strings.Contains(err.Error(), "system_prompt ") || !strings.Contains(err.Error(), "system_prompt_file") {
			t.Errorf("error %q does not name both keys", err)
		}
	}
}

func TestBadPromptFilesAreRefusedNamingFileAndReason(t *testing.T) {
	env, path := promptEnv(t)
	dir := env.Dir
	writeSettings(t, filepath.Join(dir, "empty.md"), "")
	writeSettings(t, filepath.Join(dir, "blank.md"), " \n\t\n")
	writeSettings(t, filepath.Join(dir, "latin1.md"), "caf\xe9")
	writeSettings(t, filepath.Join(dir, "big.md"), strings.Repeat("a", MaxSystemPromptBytes+1))
	if err := os.Mkdir(filepath.Join(dir, "folder"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeSettings(t, filepath.Join(dir, "locked.md"), "secret")
	if err := os.Chmod(filepath.Join(dir, "locked.md"), 0o000); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"missing.md": "no such file",
		"empty.md":   "empty",
		"blank.md":   "empty",
		"latin1.md":  "not valid UTF-8",
		"big.md":     "65536",
		"folder":     "not a regular file",
	}
	if os.Geteuid() != 0 { // root reads any file
		cases["locked.md"] = "permission denied"
	}
	for name, reason := range cases {
		t.Run(name, func(t *testing.T) {
			writeSettings(t, path, "system_prompt_file = \""+name+"\"\n")
			_, _, err := Load(env)
			if err == nil {
				t.Fatalf("prompt file %s loaded, want a refusal", name)
			}
			if !strings.Contains(err.Error(), filepath.Join(dir, name)) || !strings.Contains(err.Error(), reason) {
				t.Errorf("error %q does not name the file and %q", err, reason)
			}
		})
	}
}

func TestPromptFileAtTheSizeLimitIsAccepted(t *testing.T) {
	env, path := promptEnv(t)
	writeSettings(t, filepath.Join(env.Dir, "max.md"), strings.Repeat("a", MaxSystemPromptBytes))
	writeSettings(t, path, "system_prompt_file = \"max.md\"\n")
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.SystemPrompt) != MaxSystemPromptBytes {
		t.Errorf("prompt is %d bytes, want all %d", len(s.SystemPrompt), MaxSystemPromptBytes)
	}
}

func TestPromptFileIsReadOnceAndGrantsNoAccess(t *testing.T) {
	env, path := promptEnv(t)
	prompt := filepath.Join(env.Home, "prompts", "p.md")
	writeSettings(t, prompt, "first")
	writeSettings(t, path, "system_prompt_file = \"~/prompts/p.md\"\n")
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	writeSettings(t, prompt, "changed")
	if s.SystemPrompt != "first" {
		t.Errorf("prompt = %q after the file changed, want the text read at start", s.SystemPrompt)
	}
	if len(s.Paths.Readable) != 1 || s.Paths.Readable[0] != env.Dir || len(s.Paths.Writable) != 0 {
		t.Errorf("readable %v, writable %v; want only the default startup folder, not the prompt's folder", s.Paths.Readable, s.Paths.Writable)
	}
}

func TestTranscriptsAreOnByDefaultInTheStateDirectory(t *testing.T) {
	env, _ := testEnv(t)
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Transcripts.Enabled {
		t.Error("transcripts are off with no settings file, want on")
	}
	// The same place on every OS: macOS's Library folder is not used.
	if s.TranscriptDir != "/home/u/.local/state/angreal/transcripts" {
		t.Errorf("transcript dir = %q", s.TranscriptDir)
	}

	env.XDGStateHome = "/state"
	if s, _, err = Load(env); err != nil {
		t.Fatal(err)
	}
	if s.TranscriptDir != "/state/angreal/transcripts" {
		t.Errorf("transcript dir with XDG_STATE_HOME = %q", s.TranscriptDir)
	}
	// Listing sessions reads the folder without the settings: one name for it.
	if TranscriptDir(env) != s.TranscriptDir {
		t.Errorf("TranscriptDir(env) = %q, settings say %q", TranscriptDir(env), s.TranscriptDir)
	}
}

func TestTranscriptsCanBeTurnedOff(t *testing.T) {
	env, path := testEnv(t)
	writeSettings(t, path, "[transcripts]\nenabled = false")
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if s.Transcripts.Enabled {
		t.Error("transcripts.enabled = false left transcripts on")
	}
	if s.LogFile != "/home/u/.local/state/angreal/audit.jsonl" {
		t.Errorf("turning transcripts off moved the audit log: %q", s.LogFile)
	}
}

func TestMemoryIsOffByDefaultAndKeptInTheStateFolder(t *testing.T) {
	env, _ := testEnv(t)
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if s.Memory.Enabled || slices.Contains(s.Tools.Enabled, "remember") || slices.Contains(s.Tools.Enabled, "recall") {
		t.Errorf("defaults turn memory on: %+v, tools %v", s.Memory, s.Tools.Enabled)
	}
	if s.MemoryDir != filepath.Join(StateDir(env), "memory") || StateDir(env) != filepath.Dir(s.TranscriptDir) {
		t.Errorf("memory folder = %q, want memory beside the transcripts in %q", s.MemoryDir, StateDir(env))
	}
	elsewhere := env
	elsewhere.Dir = "/somewhere/else"
	if MemoryDir(elsewhere) != s.MemoryDir {
		t.Errorf("the memory folder depends on the start folder: %q vs %q", MemoryDir(elsewhere), s.MemoryDir)
	}
}

func TestMemoryOnAddsItsTools(t *testing.T) {
	env, path := testEnv(t)
	writeSettings(t, path, "[memory]\nenabled = true\nmax_recall_bytes = 8192\n[tools.permissions]\nremember = \"auto\"\n")
	s, _, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(s.Tools.Enabled, "remember") || !slices.Contains(s.Tools.Enabled, "recall") || s.Memory.MaxRecallBytes != 8192 {
		t.Errorf("memory on: tools %v, cap %d", s.Tools.Enabled, s.Memory.MaxRecallBytes)
	}
}

func TestMemorySettingsThatAreRefused(t *testing.T) {
	for name, c := range map[string]struct{ body, want string }{
		"misspelled key":       {"[memory]\nenabld = true\n", `"memory.enabld"`},
		"wrong type":           {"[memory]\nenabled = \"yes\"\n", `"memory.enabled"`},
		"listed as a tool":     {"[tools]\nenabled = [\"read_file\", \"recall\"]\n", "[memory] enabled"},
		"permission while off": {"[tools.permissions]\nremember = \"auto\"\n", "memory is off"},
		"cap too small":        {"[memory]\nmax_recall_bytes = 3071\n", "memory.max_recall_bytes must be at least"},
		"cap over tool output": {"[limits]\nmax_tool_output_bytes = 4096\n[memory]\nmax_recall_bytes = 8192\n", "at most limits.max_tool_output_bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			env, path := testEnv(t)
			writeSettings(t, path, c.body)
			_, _, err := Load(env)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Load = %v, want an error naming %s", err, c.want)
			}
		})
	}
}

func TestTheOldNameOfJQReadStopsAngrealAndNamesTheNewOne(t *testing.T) {
	for body, key := range map[string]string{
		"[tools]\nenabled = [\"read_file\", \"jq\"]":       "tools.enabled",
		"[tools.permissions]\njq = \"confirm\"":            "tools.permissions",
		"[tools.permissions]\njq = \"deny\"\nx = \"auto\"": "tools.permissions",
	} {
		env, path := testEnv(t)
		writeSettings(t, path, body)
		_, _, err := Load(env)
		if err == nil || !strings.Contains(err.Error(), key+" names jq") || !strings.Contains(err.Error(), "jq_read") {
			t.Errorf("%q: err = %v, want one naming %s and jq_read", body, err, key)
		}
	}
}
