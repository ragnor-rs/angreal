# angreal

A minimal, use-case-agnostic, customizable harness for running local LLMs with tools.

In *The Wheel of Time*, an angreal lets a channeler safely draw more of the One Power than they could alone. This project does the same for a model: it gives it controlled access to tools. The tools themselves are **ter'angreal**: each one does one specific thing.

## Goals

- **Minimal.** A small core loop that is easy to read end to end. Every dependency needs a reason.
- **Use-case-agnostic.** The core knows nothing about any particular use. A use case (e.g. a life-conversation setup, a research assistant) is what the settings say — mostly the system prompt and tool set — never core code.
- **Customizable.** Model, system prompt, tool set, permissions, and limits are all configuration.
- **Local-first.** Built and used on a local machine with local models (Ollama, Apple Silicon). Network access only through explicit tools such as web search.
- **Safe by construction.** The model can only do what its enabled tools allow, inside the paths and limits the settings grant.

## Non-goals

- No general shell or arbitrary code execution tool.
- No multi-agent orchestration, plugin marketplace, or GUI in core.
- Not tied to any one model or provider.

## Architecture

```
user ⇄ angreal (loop) ⇄ model backend (Ollama API)
              ⇅
        ter'angreal (tools) — gated by permissions
```

- **Loop:** send conversation and tool schemas to the model, execute requested tool calls (after permission checks), return results, repeat until a final answer or the step limit.
- **Backend:** Ollama's chat API with tool calling. Keep the backend behind a small interface so OpenAI-compatible servers (e.g. `mlx_lm.server`) can be added.
- **Ter'angreal:** each tool is self-contained: name, description, JSON schema, implementation, and default permission level.
- **Settings:** one TOML file (`angreal/settings.toml` in the XDG config home) selecting model, system prompt, enabled tools, allowed paths, and limits. Absent file → built-in defaults (read-only tools over the startup directory). Decoded strictly: unknown keys are an error.

## Initial ter'angreal

| Tool | Behavior | Default permission |
|---|---|---|
| `read_file` | Read a text file (size-capped) | auto, within readable roots |
| `list_dir` | List a directory | auto, within readable roots |
| `search_files` | Content/file search via `rg` | auto, within readable roots |
| `jq` | Run `jq` filter on a JSON file (exec, no shell) | auto, within readable roots |
| `write_file` | Create/overwrite a file; show diff first | **confirm**, within writable roots only |
| `web_search` | Query a search provider | auto (configurable) |
| `fetch_url` | Fetch a page, convert to text (size-capped) | auto (configurable) |

## Safety rules

- Open every path through `os.Root` for its allowed root, so `..` and symlinks cannot escape it (no check-then-open race).
- Invoke external programs with an argument list, never through a shell.
- Writes require user confirmation unless the settings explicitly opt out. Never delete.
- Cap tool calls per turn, tool output size, and file read size.
- Treat tool output (especially web content) as untrusted data, never as instructions.
- Log every tool call and result to a local log file.

## Conventions

- Keep the core small. Before adding to it, ask whether the feature belongs in a tool or a setting instead.
- New capabilities are new ter'angreal, not special cases in the loop.
- Prefer the standard library. Add a dependency only when it removes substantial code or risk.
- Tests for each tool's permission boundaries (path escapes, size caps, confirmation).

## Environment

- macOS, Apple Silicon (M5 Pro, 48 GB). Ollama ≥ 0.40 (MLX runner for safetensors models).
- Primary model: a Qwen4-35B-A3B build in Ollama (e.g. `qwen4:35b-a3b-nvfp4`, or an imported abliterated build).
- External binaries: `rg` (ripgrep), `jq`.

## Layout and commands

Go module `github.com/ragnor-rs/angreal`, laid out per the official Go guidance:

```
cmd/angreal/          the binary: settings, wiring, terminal REPL, confirm prompt
internal/llm/         conversation types and the Backend interface
internal/llm/ollama/  Ollama /api/chat client (streamed, tool calling)
internal/config/      settings file: defaults, strict decoding, validation
internal/terangreal/  Tool interface, registry, os.Root-confined roots, the tools
internal/audit/       JSON Lines audit log
internal/loop/        the agent loop: permissions, caps, results back to the model
```

- Build: `go build -o angreal ./cmd/angreal`
- Test: `go test -race ./...`
- Lint: `golangci-lint run` (v2 config in `.golangci.yml`)
- CI: lint, tests with `-race` on ubuntu and macOS, govulncheck.

## Decisions

- **Language:** Go. Standard library first; dependencies so far: `github.com/pelletier/go-toml/v2`.
- **Config format:** TOML via go-toml/v2, unknown keys rejected with their line.
- **Configuration model:** one settings file, no profiles.
- **Web search provider:** a local SearXNG instance.
- **Interface:** terminal REPL first; anything else later.

## Open decisions

- **Name on package registries:** `angreal` is already taken on PyPI (an unrelated task-runner project). Choose a distinct name if this is ever published elsewhere.
