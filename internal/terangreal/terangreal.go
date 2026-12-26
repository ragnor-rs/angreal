// Package terangreal holds the tools a model may use. Each ter'angreal does
// one thing: it has a name, a description, a JSON schema, an implementation
// and a default permission. The loop knows tools only through this package.
package terangreal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/ragnor-rs/angreal/internal/llm"
)

// Permission says what has to happen before a tool call runs.
type Permission string

// The permission levels.
const (
	Auto    Permission = "auto"    // runs without asking
	Confirm Permission = "confirm" // runs only after the user says yes
	Deny    Permission = "deny"    // never runs
)

// ParsePermission reads a permission from configuration.
func ParsePermission(s string) (Permission, error) {
	switch p := Permission(s); p {
	case Auto, Confirm, Deny:
		return p, nil
	default:
		return "", fmt.Errorf("unknown permission %q (want auto, confirm or deny)", s)
	}
}

// Tool is one ter'angreal.
type Tool interface {
	Spec() llm.ToolSpec
	DefaultPermission() Permission
	// Run executes the call. args is untrusted model output. The returned
	// text goes back to the model; an error is reported to it as well.
	Run(ctx context.Context, args json.RawMessage) (string, error)
}

// ErrRefused wraps the error of a call a tool refused on its own checks (a
// path outside its roots, a target it will not replace, content over its
// cap) before changing anything. The loop logs such a call as refused.
var ErrRefused = errors.New("refused")

// refuse marks err as a refusal.
func refuse(err error) error {
	return fmt.Errorf("%w: %w", ErrRefused, err)
}

// Previewer is implemented by tools that can show what a call would do
// before the user confirms it, e.g. a diff for a write.
type Previewer interface {
	Preview(ctx context.Context, args json.RawMessage) (string, error)
}

// Env is what the built-in tools are granted by the settings.
type Env struct {
	Readable       *Roots
	Writable       *Roots
	MaxReadBytes   int64
	MaxOutputBytes int // the tool output cap, for tools that stop early at it
	// MaxWriteBytes caps what write_file writes and the file it replaces.
	MaxWriteBytes int64
	// SearXNGURL is the SearXNG instance web_search queries.
	SearXNGURL string
	// MaxFetchBytes caps how much of a fetched response body is read.
	MaxFetchBytes int64
	// Memory is the session's memory; nil when memory is off, and then the
	// remember and recall tools do not exist.
	Memory *Memory
}

// Builtins returns every ter'angreal angreal ships, wired to env.
func Builtins(env Env) []Tool {
	tools := []Tool{
		&ReadFile{Roots: env.Readable, MaxBytes: env.MaxReadBytes},
		&ListDir{Roots: env.Readable},
		&WriteFile{Roots: env.Writable, MaxBytes: env.MaxWriteBytes},
		&SearchFiles{Roots: env.Readable, MaxOutputBytes: env.MaxOutputBytes},
		&JQRead{Roots: env.Readable, MaxOutputBytes: env.MaxOutputBytes},
		&JQEdit{Roots: env.Writable, Readable: env.Readable},
		&WebSearch{URL: env.SearXNGURL, MaxOutputBytes: env.MaxOutputBytes},
		&FetchURL{MaxBytes: env.MaxFetchBytes},
	}
	if env.Memory != nil {
		tools = append(tools, &Remember{Memory: env.Memory}, &Recall{Memory: env.Memory})
	}
	return tools
}

type entry struct {
	tool Tool
	perm Permission
}

// Registry is the set of tools enabled for a session, with their effective
// permissions.
type Registry struct {
	tools map[string]entry
}

// Build enables the named tools out of available, applying permission
// overrides from the settings. Unknown names are an error, so a typo in the
// settings never silently drops a tool or an override.
func Build(available []Tool, enabled []string, overrides map[string]string) (*Registry, error) {
	byName := make(map[string]Tool, len(available))
	for _, t := range available {
		byName[t.Spec().Name] = t
	}
	r := &Registry{tools: make(map[string]entry, len(enabled))}
	for _, name := range enabled {
		t, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("unknown tool %q", name)
		}
		if _, dup := r.tools[name]; dup {
			return nil, fmt.Errorf("tool %q enabled twice", name)
		}
		r.tools[name] = entry{tool: t, perm: t.DefaultPermission()}
	}
	for name, raw := range overrides {
		e, ok := r.tools[name]
		if !ok {
			return nil, fmt.Errorf("permission set for %q, which is not enabled", name)
		}
		p, err := ParsePermission(raw)
		if err != nil {
			return nil, fmt.Errorf("tool %q: %w", name, err)
		}
		e.perm = p
		r.tools[name] = e
	}
	return r, nil
}

// Lookup returns the tool and its effective permission.
func (r *Registry) Lookup(name string) (Tool, Permission, bool) {
	e, ok := r.tools[name]
	return e.tool, e.perm, ok
}

// Specs returns the specs of the tools the model may call, sorted by name so
// every request carries the same prefix. Denied tools are not advertised.
func (r *Registry) Specs() []llm.ToolSpec {
	specs := make([]llm.ToolSpec, 0, len(r.tools))
	for _, e := range r.tools {
		if e.perm != Deny {
			specs = append(specs, e.tool.Spec())
		}
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].Name < specs[j].Name })
	return specs
}

// CoerceArgs converts top-level argument values that arrived as strings to
// the type the tool's schema declares for them: some servers, mlx-lm's tool
// parser among them, pass every parameter value as a string. A string
// declared integer, number or boolean that is not a value of that type is an
// error naming the argument, the type and the value; it is never rounded or
// guessed. Values already of a non-string type, arguments declared as
// strings or not declared at all, and arguments that are not a JSON object
// are returned unchanged, for the tool's own decoding to accept or refuse.
func CoerceArgs(schema, args json.RawMessage) (json.RawMessage, error) {
	// A property's type is kept raw: a union such as ["integer","null"] is
	// not one declared type, so that property alone is left as it arrived.
	var s struct {
		Properties map[string]struct {
			Type json.RawMessage `json:"type"`
		} `json:"properties"`
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(schema, &s) != nil || json.Unmarshal(args, &obj) != nil {
		return args, nil //nolint:nilerr // not an object, or no readable schema: passed on unchanged for the tool's own decoding to refuse
	}
	names := make([]string, 0, len(obj))
	for name := range obj {
		names = append(names, name)
	}
	sort.Strings(names) // so the error for several bad values is always the same one
	changed := false
	for _, name := range names {
		var str string
		if json.Unmarshal(obj[name], &str) != nil {
			continue // not a string: nothing to convert
		}
		var typ string
		_ = json.Unmarshal(s.Properties[name].Type, &typ) // absent or a union: typ stays empty
		trimmed := strings.TrimSpace(str)
		var enc json.RawMessage
		switch typ {
		case "integer", "number":
			n, ok := jsonNumber(trimmed)
			if ok && typ == "integer" {
				_, err := n.Int64() // refuses a fraction, an exponent and overflow
				ok = err == nil
			} else if ok {
				_, err := n.Float64() // refuses a value no float64 holds
				ok = err == nil
			}
			if !ok {
				return nil, conversionError(name, typ, str)
			}
			enc = json.RawMessage(n)
		case "boolean":
			switch {
			case strings.EqualFold(trimmed, "true"):
				enc = json.RawMessage("true")
			case strings.EqualFold(trimmed, "false"):
				enc = json.RawMessage("false")
			default:
				return nil, conversionError(name, typ, str)
			}
		case "array", "object":
			if !json.Valid([]byte(trimmed)) {
				continue
			}
			enc = json.RawMessage(trimmed)
		default:
			continue
		}
		obj[name], changed = enc, true
	}
	if !changed {
		return args, nil
	}
	// Re-encoded without HTML escaping, so a string that was not converted
	// keeps the bytes it arrived with: json.Marshal would turn < into \u003c
	// in what the confirm prompt and the audit log show.
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

// jsonNumber reads s as a JSON number literal and nothing else: the JSON
// grammar has no NaN, Inf, hexadecimal, underscores, leading '+' or leading
// zeros, all of which strconv.ParseFloat accepts.
func jsonNumber(s string) (json.Number, bool) {
	if s == "" || (s[0] != '-' && (s[0] < '0' || s[0] > '9')) {
		return "", false // also keeps a quoted literal from decoding as a string
	}
	var n json.Number
	if json.Unmarshal([]byte(s), &n) != nil {
		return "", false
	}
	return n, true
}

// conversionError names the argument, the declared type and the value. The
// wording says what is accepted, so a whole number refused for its form or
// size is not told it is not an integer.
func conversionError(name, typ, value string) error {
	want := map[string]string{
		"integer": "an integer written in digits, with no fraction or exponent, that fits in 64 bits",
		"number":  "a finite number in JSON notation",
		"boolean": "a boolean, true or false",
	}[typ]
	return fmt.Errorf("invalid arguments: %q is declared %s and must be %s, got %q", name, typ, want, value)
}

// decodeArgs strictly decodes a model's arguments into v: unknown fields and
// trailing data are rejected rather than ignored.
func decodeArgs(args json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	if dec.More() {
		return fmt.Errorf("invalid arguments: trailing data")
	}
	return nil
}

// requireString returns an error naming field when s is blank.
func requireString(field, s string) error {
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("invalid arguments: %q is required", field)
	}
	return nil
}
