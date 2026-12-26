# angreal

A minimal, use-case-agnostic, customizable harness for running local LLMs with tools.

In *The Wheel of Time*, an angreal lets a channeler safely draw more of the One Power than they could alone. This project does the same for a model: it gives it controlled access to tools. The tools themselves are **ter'angreal**: each one does one specific thing.

## Goals

- **Minimal.** A small core loop that is easy to read end to end. Every dependency needs a reason.
- **Use-case-agnostic.** The core knows nothing about any particular use. A use case (e.g. a life-conversation setup, a research assistant) is what the settings say — mostly the system prompt and tool set — never core code.
- **Customizable.** Model, system prompt, tool set, permissions, and limits are all configuration.
- **Local-first.** Built and used on a local machine with local models (mlx-lm on Apple Silicon; Ollama as secondary). Network access only through explicit tools such as web search.
- **Safe by construction.** The model can only do what its enabled tools allow, inside the paths and limits the settings grant.

## Non-goals

- No general shell or arbitrary code execution tool.
- No multi-agent orchestration, plugin marketplace, or GUI in core.
- Not tied to any one model or provider.

## Architecture

```
user ⇄ angreal (loop) ⇄ model backend (OpenAI-compatible API: mlx_lm.server)
              ⇅
        ter'angreal (tools) — gated by permissions
```

- **Loop:** send conversation and tool schemas to the model, execute requested tool calls (after permission checks), return results, repeat until a final answer or the step limit.
- **Backend:** an OpenAI-compatible `/v1/chat/completions` client with tool calling. The primary target is `mlx_lm.server` (see "Model backend" below). It sits behind a small interface: base URL, model, and sampling params come from the settings, so Ollama (`/v1` endpoint) or other servers work without code changes.
- **Ter'angreal:** each tool is self-contained: name, description, JSON schema, implementation, and default permission level.
- **Settings:** one TOML file (`angreal/settings.toml` in the XDG config home) selecting backend, model, sampling, reasoning effort and display, the minimum macOS GPU memory cap to warn below, system prompt (inline, or read once at start from a file `system_prompt_file` names), enabled tools, allowed paths, the SearXNG address `web_search` queries, limits (including the conversation token budget), how many recent turns compaction keeps, whether sessions are saved as transcripts (on by default, in `angreal/transcripts` in the XDG state home), and whether memory is on (off by default; when on it adds the `remember` and `recall` tools, with notes in `angreal/memory` in the XDG state home, one memory shared across start folders). Absent file → built-in defaults (local mlx_lm.server, read-only tools over the startup directory). Decoded strictly: unknown keys are an error.

## Initial ter'angreal

| Tool | Behavior | Default permission |
|---|---|---|
| `read_file` | Read a text file (size-capped) | auto, within readable roots |
| `list_dir` | List a directory | auto, within readable roots |
| `search_files` | Content/file search via `rg` | auto, within readable roots |
| `jq_read` | Run `jq` filter on a JSON file and return the result (exec, no shell) | auto, within readable roots |
| `jq_edit` | Change an existing JSON file (up to 8 MB) with a `jq` filter, keeping its layout; show diff first | **confirm**, within writable roots only |
| `write_file` | Create/overwrite a file; show diff first | **confirm**, within writable roots only |
| `web_search` | Query a search provider | auto (configurable) |
| `fetch_url` | Fetch a page, convert to text (size-capped) | auto (configurable) |
| `remember` | Save a short note to memory, with its source; never removes one | **confirm**; exists only with `[memory] enabled` |
| `recall` | Return remembered notes matching a keyword query, as data (capped, whole notes) | auto; exists only with `[memory] enabled` |

## Safety rules

- Open every path through `os.Root` for its allowed root, so `..` and symlinks cannot escape it (no check-then-open race).
  - The one exception is a path handed to an external program, which opens it by name: `search_files` checks each component of the path through `os.Root` and refuses any symlink, then hands the path to `rg`, which does not follow symlinks below it. A symlink swapped into the path by another process between the check and `rg`'s open is not caught; no tool can create a symlink, so the model alone cannot open that window.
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

## Model backend (primary: mlx-lm)

- **Model:** `~/models/qwen4-abl/Qwen4-35B-A3B-abliterated-MLX-34GB` (orcarouter abliterated Qwen4-35B-A3B, MLX mixed 4/8-bit, ~34 GB).
- **Runtime:** `~/.venvs/mlx` with mlx 0.32.5 and mlx-lm pinned to commit `7b35ab5` (unmerged PR #2140, Qwen4 support). Released mlx-lm cannot load this model. Do not upgrade the env casually.
- **Server:** run from `~` (not from inside the model folder, which contains Python files):
  ```
  ~/.venvs/mlx/bin/mlx_lm.server --model ~/models/qwen4-abl/Qwen4-35B-A3B-abliterated-MLX-34GB --host 127.0.0.1 --port 8080
  ```
  Endpoint: `http://127.0.0.1:8080/v1/chat/completions`.
- **Tool calls:** the Qwen4 chat template emits `<tool_call>\n<function=NAME>\n<parameter=ARG>\nVALUE\n</parameter>\n</function>\n</tool_call>`. mlx-lm auto-selects its `qwen3_coder` tool parser for it, so responses should carry OpenAI-style `tool_calls`. This was verified only statically, so the first implementation task is a live check. Parameter values arrive as strings: coerce them using the tool's JSON schema.
- **Thinking:** on by default; output contains reasoning before the answer. The template accepts `reasoning_effort` (xhigh/high/low/off) or `enable_thinking=false` (needed for "off", since mlx-lm passes `enable_thinking=true` by default). Pass these via `mlx_lm.server --chat-template-args` or per-request template kwargs. Reasoning ends at `</think>` (each reply starts after a template-inserted `<think>`). angreal must hide or dim reasoning and send the system prompt once per conversation. Vanilla `mlx_lm.chat` does neither: it re-sends the system prompt every turn.
- **No custom wrapper scripts around mlx-lm.** Use vanilla `mlx_lm.server`; all chat UX lives in angreal. The harness must separate reasoning from the answer (and never feed it back as user-visible content), and allow a large `max_tokens` (≥ 8192).
- **Sampling defaults:** temperature 1.0, top_p 0.95, top_k 20.
- **Memory constraints (48 GB Mac):**
  - The macOS GPU cap must be raised once per boot: `sudo sysctl iogpu.wired_limit_mb=42000`. With `backend.min_gpu_wired_limit_mb = 42000` in the settings, angreal reads the cap at startup and prints that command if it is lower, rather than letting Metal fail with `Insufficient Memory`; the built-in defaults set no minimum, so nothing is checked without it.
  - Only one model instance fits in memory. The server cannot run alongside `mlx_lm.chat`.
- **Context:** the model allows 1M tokens, but the practical budget here is 32K–64K. PR #2140 has a known cache leak that can crash Metal at around 15K generated tokens. angreal takes each conversation's size from the token usage the server reports (`stream_options.include_usage`, which the pinned `mlx_lm.server` honours), or estimates it from the text, and warns after every reply past `limits.token_budget` (default 32768). With the warning it offers to replace the turns older than the last `compaction.keep_turns` (default 4) with a summary the model writes in a separate, tool-less request; it compacts only on the person's yes, and never drops history otherwise. The audit log records each compaction with its summary; the replaced messages stay only in the transcript, so with transcripts off they are kept nowhere.
- **Facts:** the model can invent citations (observed: fabricated study authors). Settings meant for factual discussion should encourage `web_search` for verification.

## Environment

- macOS, Apple Silicon (M5 Pro, 48 GB). Python 3.14 default (`python3`), 3.13 available.
- Secondary backend: Ollama 0.40.23 (OpenAI-compatible at `http://127.0.0.1:11434/v1`). The MLX model above cannot be imported into Ollama: Ollama's Qwen4 importer requires the original HF BF16 layout.
- External binaries: `rg` (ripgrep; install with `brew install ripgrep` if missing), `jq`.
- Existing system prompts live in `~/models/prompts/` (e.g. `critic.md`); a prompt there can be named by the settings' `system_prompt_file`.

## Layout

Go module `github.com/ragnor-rs/angreal`, laid out per the official Go guidance. Build, test and lint commands are in the README.

```
cmd/angreal/          the binary: settings, wiring, terminal REPL, confirm prompt, session list and resume
internal/llm/         conversation types and the Backend interface
internal/llm/openai/  OpenAI-compatible /chat/completions client (streamed, tool calling)
internal/config/      settings file: defaults, strict decoding, validation
internal/terangreal/  Tool interface, registry, os.Root-confined roots, the tools
internal/audit/       JSON Lines audit log
internal/transcript/  JSON Lines session transcript: every message and tool decision, written and read back
internal/memory/      notes kept across sessions: owner-only JSON Lines store, keyword search
internal/loop/        the agent loop: permissions, caps, results back to the model
contrib/claude-code/  the Claude Code hook and settings that keep transcripts, memory and the audit log from Claude Code
.mjolnir/             generated: the check over the governed documents that CI runs
```

- **Transcripts, memory and the audit log are never read from Claude Code.** They hold conversations with the local model and everything it read. Tests write them under temp folders only.
- **The mjolnir toolkit writes `.mjolnir/` and `.github/workflows/mjolnir-*.yml` from `.claude/mjolnir.yaml`.** Do not edit them: change the configuration and run the toolkit's `install.py install --skills-root <checkout>` again. The same command installs the `commit-msg` hook that takes tool credits out of commit messages; a clone does not carry that hook, so run it once per clone.

## Decisions

- **Language:** Go. Standard library first; dependencies so far: `github.com/pelletier/go-toml/v2`, and `golang.org/x/net` (with `golang.org/x/text` beneath it) for `fetch_url`: `html` parses pages as a browser does and `html/charset` converts their character sets. The standard library has neither, and a hand-written HTML parser over untrusted pages is the larger risk.
- **Config format:** TOML via go-toml/v2, unknown keys rejected with their line.
- **Configuration model:** one settings file, no profiles.
- **Backend protocol:** OpenAI-compatible `/v1/chat/completions` only; Ollama is reached through its `/v1` endpoint.
- **Web search provider:** a local SearXNG instance.
- **Interface:** terminal REPL first; anything else later.

## Open decisions

- **Name on package registries:** `angreal` is already taken on PyPI (an unrelated task-runner project). Choose a distinct name if this is ever published elsewhere.
