# angreal

A minimal harness for running local LLMs with tools.

In *The Wheel of Time*, an angreal lets a channeler safely draw more of the One Power than they
could alone. angreal does the same for a local model: it gives it controlled access to tools —
**ter'angreal** — each of which does one thing, inside the folders and limits you grant.

> Status: early. The core loop and the read-only file tools work; more tools are tracked in the
> issues.

## What it does

- Talks to a model behind an OpenAI-compatible chat API — [mlx-lm](https://github.com/ml-explore/mlx-lm)'s
  `mlx_lm.server`, Ollama's `/v1` endpoint, or similar — streaming its replies to your terminal.
  No API key is sent: angreal is for local servers.
- Shows the model's reasoning as it streams, dimmed (or between `[thinking]` markers when the
  output is not a terminal), or hides it behind a `[thinking…]` sign, and never sends it back to
  the model. How hard the model reasons, including not at all, is a setting. Reasoning is known
  as such when the server sends it in a field of its own (as `mlx_lm.server` does) or opens it
  with `<think>`; reasoning streamed after a `<think>` the chat template left in the prompt is
  only known once `</think>` arrives, so it is shown as plain text up to there, then dropped
  from what is sent back. A reply the server cut off at
  `max_tokens` is reported as cut off, and any tool call in it is not run.
- Lets the model call tools. Today: `read_file`, `list_dir` and `search_files`, which searches file
  contents or file names with [ripgrep](https://github.com/BurntSushi/ripgrep). It skips hidden
  files, git-ignored files and symbolic links, refuses a path that goes through a symbolic link,
  ignores any ripgrep config file, and stops a search after 10 seconds. Arguments a server sends
  as strings (as `mlx_lm.server` does) are converted to the integer, number or boolean type the
  tool declares before you are asked, the tool runs and the call is logged; a value that is not
  of that type is refused and the model told which argument was wrong.
- Confines every file access to the folders you grant, using Go's `os.Root`, so `..` and symlinks
  cannot reach outside them. Folders inside other users' homes, or containing them, are refused.
- Asks you before any tool marked `confirm` runs, and never runs a tool marked `deny`.
- Caps steps per turn, tool calls per turn, tool output and file reads.
- Warns you when a conversation grows past a token budget, so you can start a fresh one before the
  model slows down or its server runs out of memory.
- Writes every tool call — run, declined, denied, refused, unknown or over a cap — to an audit log, one
  JSON object per line. If the log cannot be written, the session stops rather than run unlogged.
- Saves every session as a transcript you can read later: the whole conversation, every tool call
  and the decision taken on it, and every tool result. It is on by default and can be turned off
  (see [Transcripts](#transcripts)).

## Requirements

- Go (the version in `go.mod`)
- [ripgrep](https://github.com/BurntSushi/ripgrep) (`rg`) on your `PATH`, for `search_files`
  (`brew install ripgrep`, or your system's package). Without it the tool tells the model it is
  not available; the tests need it and fail without it.
- A running model server with an OpenAI-compatible API and a model that supports tool calling.
  By default angreal talks to `http://127.0.0.1:8080/v1`, where `mlx_lm.server` listens:

  ```sh
  mlx_lm.server --model <your model> --host 127.0.0.1 --port 8080
  ```

  For Ollama, set `backend.url` to `http://127.0.0.1:11434/v1` and `model` to the model's name.

## Build and run

```sh
go build -o angreal ./cmd/angreal
cd ~/some/project   # the folder you want the model to be able to read
/path/to/angreal
```

Type a message and press Enter. Ctrl-C cancels the current turn (including a pending
confirmation); Ctrl-D quits.

With no settings file, angreal runs on built-in defaults: the local `mlx_lm.server` and whatever
model it has loaded, `read_file`, `list_dir` and `search_files` only, **read access to the folder you start it
in**, and nothing writable.

> ⚠️ Don't start angreal from your home folder with the defaults: the model could then read
> anything in it. Start it in the folder you want it to see, or set `paths.readable`.

## Settings

angreal reads one file, `angreal/settings.toml` in your config folder:
`$XDG_CONFIG_HOME/angreal/settings.toml`, or `~/.config/angreal/settings.toml` when
`XDG_CONFIG_HOME` is not set (on macOS too). Every key is optional; anything you leave out keeps its
default. Unknown or misspelled keys stop angreal at start rather than being ignored. The example
below shows every key with its default.

```toml
# Sent with every request. Empty: the server uses the model it has loaded.
model = ""
system_prompt = """
You are a helpful assistant running locally. ...
"""
# Where the audit log goes. Default: $XDG_STATE_HOME/angreal/audit.jsonl,
# or ~/.local/state/angreal/audit.jsonl.
# log_file = "~/.local/state/angreal/audit.jsonl"

[backend]
url = "http://127.0.0.1:8080/v1"   # an OpenAI-compatible API root
max_tokens = 8192
temperature = 1.0
top_p = 0.95
top_k = 20                         # 0 leaves it to the server
# Sent to the chat template: "xhigh", "high", "low" or "off" ("off" also sends
# enable_thinking = false). Left out, the server's default applies.
# reasoning_effort = "low"
# macOS only: the GPU wired memory cap, in MB, the model server needs. When set,
# angreal warns at start if the cap is lower (see below). Left out, nothing is checked.
# min_gpu_wired_limit_mb = 42000

[paths]
# Folders the model may read. Relative paths are taken from the folder angreal
# is started in; ~ is your home folder. Listing paths here replaces the default.
readable = ["."]
writable = []

[limits]
max_steps = 20                 # model round trips per turn
max_tool_calls_per_turn = 8
max_tool_output_bytes = 32768  # at least 256; longer results are cut, and the model is told
                               # (search_files stops ripgrep once its results pass this)
max_read_bytes = 262144        # longer files are cut, and the model is told
token_budget = 32768           # conversation size past which you are warned

[display]
reasoning = "dimmed"           # or "hidden": a [thinking…] sign instead of the reasoning

[transcripts]
enabled = true                 # false: no transcript is written (the audit log stays on)

[tools]
enabled = ["read_file", "list_dir", "search_files"]

[tools.permissions]
# Override a tool's default permission: "auto", "confirm" or "deny".
# list_dir = "confirm"
```

## Long conversations

Every request sends the whole conversation, so it grows with each turn, and a local model slows
down, or its server runs out of memory, well before the model's nominal context limit.
`limits.token_budget` is the size, in tokens, past which angreal warns you: after every reply that
leaves the conversation past it, angreal prints its size and the budget. angreal never drops or
shortens earlier messages to stay under it. To start a fresh conversation, press Ctrl-D and start
angreal again.

The size is the token count the server reports for the latest request: the prompt it was sent and
everything the model generated, its reasoning included (angreal asks for it with
`stream_options.include_usage`; `mlx_lm.server` and Ollama report it). Reasoning is not sent back
to the model, so with thinking on this runs above what the next request will carry, which is the
side to err on. Where the server reports no usage, angreal estimates the size from the
conversation's text at about four bytes a token, leaving the reasoning out, and the warning says it
is an estimate.

## The GPU memory cap on macOS

On Apple Silicon, macOS caps how much memory the GPU may wire, and a large model can need more
than the default allows. The server then fails mid-conversation with a Metal
`Insufficient Memory` error. Set `backend.min_gpu_wired_limit_mb` to what your model needs and angreal
reads the cap at start, before the first prompt. If the cap is lower, which includes `0`, the
system default, angreal prints the current value, the minimum and the command that raises the cap
to it:

```sh
sudo sysctl iogpu.wired_limit_mb=<the minimum>
```

angreal never runs this itself. The cap resets at every reboot, so the warning comes back after
one. On another OS, or when the cap cannot be read, angreal says it was not checked and starts
normally. The check reads the machine angreal runs on, so it only means something when the model
server runs on the same machine.

## Transcripts

Every session is saved as a transcript, unless the settings say `[transcripts] enabled = false`.
Each session gets a file of its own in the `transcripts` folder of angreal's state folder:
`$XDG_STATE_HOME/angreal/transcripts/`, or `~/.local/state/angreal/transcripts/` when
`XDG_STATE_HOME` is not set (on macOS too). The start banner names the session's file.

A transcript is JSON Lines, one object per line, readable without angreal. The first line
(`"type": "session"`) records when the session started, the model the settings name and the
server's address. Then, in order, each `"type": "message"` line holds a message of the
conversation (system prompt, your messages, the model's replies with any tool calls it asked for
and the model the server says produced them, and each tool result as the model received it), and
each `"type": "tool_call"` line holds a tool call's arguments and the decision taken on it (`auto`,
`confirmed`, `declined`, `denied`, `refused`, `unknown`, `over_limit`). Every line has a `time` and
says which `role` or `tool` it belongs to. Model reasoning is not recorded: it is never part of the
conversation the model is sent.

```sh
jq -r 'select(.type == "message") | "\(.role): \(.content)"' ~/.local/state/angreal/transcripts/<file>.jsonl
```

Each entry is written as it happens, so a session ended with Ctrl-C, or killed outright, leaves
everything up to the last completed message. If a transcript cannot be created or written,
angreal says so and the session goes on unrecorded. angreal never deletes or rewrites a transcript;
removing old ones is up to you. Turning transcripts off does not turn off the audit log.

**A transcript holds everything the model saw, file contents and web pages included**, so it can
be as sensitive as anything the session read. Transcripts and their folder are readable only by
you.

### Keeping transcripts from Claude Code

A conversation with a local model should not reach a hosted one. If you use Claude Code on the same
machine, [`contrib/claude-code/`](contrib/claude-code/) has what keeps it from reading transcripts
in any project:

1. Copy `angreal-transcript-guard.py` to `~/.claude/hooks/`.
2. Merge `settings-snippet.json` into `~/.claude/settings.json`. Its `Read` deny rules cover Claude
   Code's file tools. Its `PreToolUse` hook refuses Read, Grep, Glob and NotebookEdit calls inside
   the transcript folder, and shell commands (`cat`, `head`, `jq`, `grep`, `cp` and the like) that
   name it, the state folder around it, or `XDG_STATE_HOME`, or that run from inside it.

If you set `XDG_STATE_HOME`, add deny rules for that folder as well. The hook works on a
command's text, so a command that reaches the folder without naming it (a `find` over your home
folder, say) is not caught. Claude Code's sandbox (`sandbox.filesystem.denyRead`) is what closes
that. None of this stops you from reading your own transcripts.

## Reading the audit log

```sh
jq . ~/.local/state/angreal/audit.jsonl
jq 'select(.decision != "auto")' ~/.local/state/angreal/audit.jsonl
```

## Development

```sh
go test -race ./...
golangci-lint run
python3 -I -m unittest discover -s contrib/claude-code   # the transcript guard
```

## License

MIT — see [LICENSE](LICENSE).
