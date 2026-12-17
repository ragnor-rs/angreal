# angreal

A minimal harness for running local LLMs with tools.

In *The Wheel of Time*, an angreal lets a channeler safely draw more of the One Power than they
could alone. angreal does the same for a local model: it gives it controlled access to tools —
**ter'angreal** — each of which does one thing, inside the folders and limits you grant.

> Status: early. The core loop and the read-only file tools work; more tools are tracked in the
> issues.

## What it does

- Talks to a model served by [Ollama](https://ollama.com), streaming its replies to your terminal.
- Lets the model call tools. Today: `read_file` and `list_dir`.
- Confines every file access to the folders you grant, using Go's `os.Root`, so `..` and symlinks
  cannot reach outside them.
- Asks you before any tool marked `confirm` runs, and never runs a tool marked `deny`.
- Caps steps per turn, tool calls per turn, tool output and file reads.
- Writes every tool call — run, declined, denied, unknown or over a cap — to an audit log, one
  JSON object per line.

## Requirements

- Go (the version in `go.mod`)
- Ollama, running, with the model you want pulled. The default is `qwen4:35b-a3b-nvfp4`:

  ```sh
  ollama pull qwen4:35b-a3b-nvfp4
  ```

## Build and run

```sh
go build -o angreal ./cmd/angreal
cd ~/some/project   # the folder you want the model to be able to read
/path/to/angreal
```

Type a message and press Enter. Ctrl-C cancels the current turn; Ctrl-D quits.

With no settings file, angreal runs on built-in defaults: the default model, `read_file` and
`list_dir` only, **read access to the folder you start it in**, and nothing writable.

> ⚠️ Don't start angreal from your home folder with the defaults: the model could then read
> anything in it. Start it in the folder you want it to see, or set `paths.readable`.

## Settings

angreal reads one file, `angreal/settings.toml` in your config folder:
`$XDG_CONFIG_HOME/angreal/settings.toml`, or `~/.config/angreal/settings.toml` when
`XDG_CONFIG_HOME` is not set (on macOS too). Every key is optional; anything you leave out keeps its
default. Unknown or misspelled keys stop angreal at start rather than being ignored.

```toml
model = "qwen4:35b-a3b-nvfp4"
system_prompt = """
You are a helpful assistant running locally. ...
"""
# Where the audit log goes. Default: $XDG_STATE_HOME/angreal/audit.jsonl,
# or ~/.local/state/angreal/audit.jsonl.
log_file = "~/.local/state/angreal/audit.jsonl"

[backend]
kind = "ollama"
url = "http://localhost:11434"

[paths]
# Folders the model may read. Relative paths are taken from the folder angreal
# is started in; ~ is your home folder. Listing paths here replaces the default.
readable = ["."]
writable = []

[limits]
max_steps = 20                 # model round trips per turn
max_tool_calls_per_turn = 8
max_tool_output_bytes = 32768  # longer tool results are cut, and the model is told
max_read_bytes = 262144        # longer files are cut, and the model is told

[tools]
enabled = ["read_file", "list_dir"]

[tools.permissions]
# Override a tool's default permission: "auto", "confirm" or "deny".
# list_dir = "confirm"
```

## Reading the audit log

```sh
jq . ~/.local/state/angreal/audit.jsonl
jq 'select(.decision != "auto")' ~/.local/state/angreal/audit.jsonl
```

## Development

```sh
go test -race ./...
golangci-lint run
```

CI runs golangci-lint, the tests with `-race` on Linux and macOS, and govulncheck.

## License

MIT — see [LICENSE](LICENSE).
