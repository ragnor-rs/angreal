// Package terangreal holds the tools a model may use. Each ter'angreal does
// one thing: it has a name, a description, a JSON schema, an implementation
// and a default permission. The loop knows tools only through this package.
package terangreal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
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
}

// Builtins returns every ter'angreal angreal ships, wired to env.
func Builtins(env Env) []Tool {
	return []Tool{
		&ReadFile{Roots: env.Readable, MaxBytes: env.MaxReadBytes},
		&ListDir{Roots: env.Readable},
		&SearchFiles{Roots: env.Readable, MaxOutputBytes: env.MaxOutputBytes},
	}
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
// the type the tool's schema gives them, where the string parses as that
// type: some servers pass every parameter value as a string. Anything else,
// including arguments that are not a JSON object, is returned unchanged for
// the tool's own decoding to accept or refuse.
func CoerceArgs(schema, args json.RawMessage) json.RawMessage {
	var s struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(schema, &s) != nil || json.Unmarshal(args, &obj) != nil {
		return args
	}
	changed := false
	for name, raw := range obj {
		var str string
		if json.Unmarshal(raw, &str) != nil {
			continue // not a string: nothing to coerce
		}
		var v any
		var err error
		switch s.Properties[name].Type {
		case "integer":
			v, err = strconv.ParseInt(strings.TrimSpace(str), 10, 64)
		case "number":
			v, err = strconv.ParseFloat(strings.TrimSpace(str), 64)
		case "boolean":
			v, err = strconv.ParseBool(strings.TrimSpace(str))
		case "array", "object":
			trimmed := strings.TrimSpace(str)
			if json.Valid([]byte(trimmed)) {
				obj[name], changed = json.RawMessage(trimmed), true
			}
			continue
		default:
			continue
		}
		if err != nil {
			continue
		}
		enc, _ := json.Marshal(v)
		obj[name], changed = enc, true
	}
	if !changed {
		return args
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return args
	}
	return out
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
