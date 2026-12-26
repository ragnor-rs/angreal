# angreal

A minimal harness for running local LLMs with tools.

In *The Wheel of Time*, an angreal lets a channeler safely draw more of the One Power than they
could alone. angreal does the same for a local model: it gives it controlled access to tools —
**ter'angreal** — each of which does one thing, inside the folders and limits you grant.

> Status: early. The core loop, the read-only file tools and web search work; more tools are
> tracked in the issues.

## What it does

- Talks to a model behind an OpenAI-compatible chat API — [mlx-lm](https://github.com/ml-explore/mlx-lm)'s
  `mlx_lm.server`, Ollama's `/v1` endpoint, or similar — streaming its replies to your terminal.
  No API key is sent: angreal is for local servers.
- Shows the model's reasoning as it streams, dimmed (or between `[thinking]` markers when the
  output is not a terminal), or hides it behind a `[thinking…]` sign, and never sends it back to
  the model. How hard the model reasons, including not at all, is a setting. Reasoning is known
  as such when the server sends it in a field of its own (as `mlx_lm.server` does) or opens it
  with `<think>`; reasoning streamed after a `<think>` the chat template left in the prompt is
  only known once `</think>` arrives, so it is shown as answer text up to there, then dropped
  from what is sent back. A reply the server cut off at
  `max_tokens` is reported as cut off, and any tool call in it is not run.
- Shows the model's Markdown answers as formatted text on a terminal, line by line as they
  stream (see [How answers are shown](#how-answers-are-shown)).
- Lets the model call tools. Today: `read_file`, `list_dir`, `search_files`, `jq_read`,
  `write_file` (see [Letting the model write files](#letting-the-model-write-files)),
  `jq_edit` (see [Letting the model edit JSON files](#letting-the-model-edit-json-files)),
  `web_search` (see [Web search](#web-search)) and `fetch_url` (off unless you enable it; see below).
  `search_files` searches file contents or file names with [ripgrep](https://github.com/BurntSushi/ripgrep). It skips hidden
  files, git-ignored files and symbolic links, refuses a path that goes through a symbolic link,
  ignores any ripgrep config file, and stops a search after 10 seconds. `jq_read` runs a
  [jq](https://jqlang.org) filter on one JSON file. angreal opens the file itself and hands it
  to jq on standard input, so jq opens no file by name; jq sees none of angreal's environment variables, a
  filter that starts with a comment or a `module`, `import` or `include` directive is refused, a
  file over 64 MB is refused rather than cut (`max_read_bytes` does not apply to `jq_read`), and jq is
  stopped after 10 seconds or once its output passes `max_tool_output_bytes`. Nothing limits the
  memory jq takes within those 10 seconds, so a filter such as `[range(1e9)]` can briefly use
  gigabytes. Arguments a server sends as strings (as `mlx_lm.server` does) are converted to the integer, number or boolean type the
  tool declares before you are asked, the tool runs and the call is logged; a value that is not
  of that type is refused and the model told which argument was wrong.
- Searches the web with `web_search`, off by default, through a [SearXNG](https://docs.searxng.org/)
  instance whose address you set (see [Web search](#web-search)). It contacts that address and
  nothing else.
- `fetch_url`, when you enable it, fetches a web page over http or https and gives the model its
  text: HTML is turned into plain text without scripts, styles or markup, the page's character set
  is converted to UTF-8, and anything that is not text (an image, a download) is reported as such.
  It refuses every other scheme, and any address on your machine or local network (loopback,
  private, link-local and similar ranges), checked at every connection, redirects included; it
  uses no proxy. Because it refuses `198.18.0.0/15`, it does not work behind a proxy tool that
  answers every name with an address from that range (a "fake IP" mode). It reads at most `limits.max_fetch_bytes`
  of a page and gives up after 20 seconds. Page text reaches the model only as a tool result.
  With `read_file` and `fetch_url` both enabled, a model steered by a page could put file contents
  into an address it fetches; set `fetch_url = "confirm"` under `[tools.permissions]` to approve
  each fetch.
- Confines every file access to the folders you grant, using Go's `os.Root`, so `..` and symlinks
  cannot reach outside them. Folders inside other users' homes, or containing them, are refused.
- Asks you before any tool marked `confirm` runs, and never runs a tool marked `deny`.
- Caps steps per turn, tool calls per turn, tool output, file reads, file writes and fetched pages.
- Warns you when a conversation grows past a token budget, before the model slows down or its server
  runs out of memory, and offers to replace its older turns with a summary the model writes; nothing
  is replaced unless you answer yes (see [Long conversations](#long-conversations)).
- Writes every tool call — run, declined, denied, refused, unknown or over a cap — to an audit log, one
  JSON object per line. If the log cannot be written, the session stops rather than run unlogged.
- Saves every session as a transcript you can read later: the whole conversation, every tool call
  and the decision taken on it, and every tool result. It is on by default and can be turned off
  (see [Transcripts](#transcripts)).
- Lists the saved sessions and carries one on where it left off, with the model seeing the earlier
  conversation and no recorded tool call run again (see [Resuming a session](#resuming-a-session)).
- Remembers notes across sessions when you turn memory on: the model saves short notes you approve,
  and recalls them by keyword in later sessions. You can list and remove them; they stay on your
  machine (see [Memory](#memory)).

## Requirements

- Go (the version in `go.mod`)
- [ripgrep](https://github.com/BurntSushi/ripgrep) (`rg`) on your `PATH`, for `search_files`
  (`brew install ripgrep`, or your system's package). Without it the tool tells the model it is
  not available; the tests need it and fail without it.
- [jq](https://jqlang.org) on your `PATH`, for the `jq_read` and `jq_edit` tools (`brew install jq`, or your
  system's package). Without it the tools tell the model it is not available; the tests need it
  and fail without it.
- For `web_search` only: a SearXNG instance that serves JSON results (see [Web search](#web-search)).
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

```sh
angreal                  # start a new session
angreal sessions         # list the saved sessions, newest first
angreal resume ID|PATH   # carry on a saved session (see "Resuming a session")
angreal memory list      # show the remembered notes (see "Memory")
angreal memory forget ID # remove one remembered note
```

With no settings file, angreal runs on built-in defaults: the local `mlx_lm.server` and whatever
model it has loaded, `read_file`, `list_dir`, `search_files` and `jq_read` only, **read access to the folder you start it
in**, and nothing writable.

> ⚠️ Don't start angreal from your home folder with the defaults: the model could then read
> anything in it. Start it in the folder you want it to see, or set `paths.readable`.

## Settings

angreal reads one file, `angreal/settings.toml` in your config folder:
`$XDG_CONFIG_HOME/angreal/settings.toml`, or `~/.config/angreal/settings.toml` when
`XDG_CONFIG_HOME` is not set (on macOS too). Every key is optional; anything you leave out keeps its
default. Unknown or misspelled keys stop angreal at start rather than being ignored. So does the tool
name `jq`, which is now `jq_read`: change it under `[tools]` and `[tools.permissions]`. The example
below shows every key with its default.

```toml
# Sent with every request. Empty: the server uses the model it has loaded.
model = ""
system_prompt = """
You are a helpful assistant running locally. ...
"""
# Or keep the prompt in a file of its own, instead of system_prompt above
# (stating both stops angreal at start). See "The system prompt" below.
# system_prompt_file = "~/models/prompts/critic.md"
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
# Folders write_file may create or replace files in, and jq_edit may change
# files in. None by default.
writable = []

[limits]
max_steps = 20                 # model round trips per turn
max_tool_calls_per_turn = 8
max_tool_output_bytes = 32768  # at least 256; longer results are cut, and the model is told
                               # (search_files stops ripgrep and jq_read stops jq once their output passes this)
max_read_bytes = 262144        # read_file cuts longer files, and the model is told
max_write_bytes = 262144       # write_file refuses longer content, and longer files to replace
                               # (jq_edit has a fixed limit of 8 MB instead)
max_fetch_bytes = 2097152      # fetch_url reads no more of a page than this, and the model is told
token_budget = 32768           # conversation size past which you are warned and offered compaction

[display]
reasoning = "dimmed"           # or "hidden": a [thinking…] sign instead of the reasoning
markdown = true                # false: answers are printed as written, even on a terminal

[transcripts]
enabled = true                 # false: no transcript is written (the audit log stays on)

[compaction]
keep_turns = 4                 # most recent turns kept word for word when older ones are summarised

[memory]
enabled = false                # true: add the remember and recall tools (see "Memory" below)
max_recall_bytes = 4096        # most remembered text one recall returns, in whole notes (at least 3072)

[web_search]
# The root of the SearXNG instance web_search queries. Required when web_search
# is in tools.enabled; angreal refuses to start without it.
# url = "http://127.0.0.1:8888"

[tools]
enabled = ["read_file", "list_dir", "search_files", "jq_read"]   # add "web_search" to search the web, "fetch_url" to read pages

[tools.permissions]
# Override a tool's default permission: "auto", "confirm" or "deny".
# list_dir = "confirm"
```

## How answers are shown

On a terminal, angreal renders the Markdown in the model's answers. Each line is shown as soon as
the model finishes it, and the text after the last line break is shown when the reply ends. Styling
uses bold, italic, underline and dim, never colours, so it reads on light and dark backgrounds.
Lines break where the model broke them.

| Markdown | Shown as |
|---|---|
| `# Heading` to `###### Heading`, with or without closing `#`s | bold; a level-1 heading is also underlined |
| `**bold**`, `*emphasis*` or `_emphasis_`, `***both***` | bold, italic, bold italic |
| `` `code` `` | dim |
| a fenced code block (```` ``` ```` or `~~~`) | dim, each line exactly as written, fence lines included |
| `- item`, `* item`, `+ item` | `• item`, with its indentation kept |
| `1. item`, `1) item` | as written: the model's own numbers are kept |
| `> quote` | `│ quote` |
| `[text](target)` | the text underlined, then the target in parentheses: `text (target)` |

Everything else is shown as written, character for character: tables (any line holding a `|`
outside code), images, horizontal rules, the `===` or `---` line under a heading written that way,
raw HTML, strikethrough, footnotes and link definitions, task-list items (`- [ ]`), and indented
code blocks. The text line of a heading underlined with `===` or `---` is shown when it ends, before
the underline arrives, so it is shown like any other line: plain text stays as written, and bold or
emphasis in it is rendered.
An `*`, `_` or backtick that does not open and close a construct on the same line is shown as
written, and `_` inside a word (`snake_case_name`) never starts emphasis. A backslash before a
punctuation character (`\*`, `\_`, `` \` ``, `\#`) shows that character literally.

A link's target is always printed, as text, so a link whose text names one place cannot hide that
it points to another. Control characters and escape sequences in an answer are shown written out
(`\x1b`) wherever they appear, so an answer cannot move the cursor, change colours or hide text;
the only escape sequences angreal writes are its own styling, which is reset at the end of every
line. Reasoning the server marks as such is never rendered: it is dimmed or hidden as
`display.reasoning` says. Reasoning streamed after a `<think>` the chat template left in the prompt
is only known as reasoning once `</think>` arrives, so up to there it is shown, and rendered, as
answer text; at `</think>` every block it opened is closed, so the answer starts with none carried
over.

When the output is not a terminal (piped or redirected to a file), answers are printed exactly as
the model wrote them. Rendering only changes what is shown: the conversation sent back to the model
and the transcript keep the model's raw text. To print answers as written on a terminal too, set
`markdown = false` under `[display]` in the settings. The start banner's `markdown:` line says
whether answers are rendered, and if not, why not.

## The system prompt

The system prompt is sent once, at the start of the conversation. Write it inline as
`system_prompt`, or name a file that holds it with `system_prompt_file`, so you can keep prompts in
a folder of your own and point angreal at one. Not both: a settings file stating both keys stops
angreal at start, naming them. With neither, the built-in default prompt is used. The start banner
says which prompt is in force: the file's path, inline, or the built-in default.

`system_prompt_file` is resolved like the other paths: `~` is your home folder, and a relative path
is taken from the folder angreal is started in. angreal reads the file once, at start; editing it
while angreal runs does not change the running conversation. The file must be a regular file of
UTF-8 text, not empty, and at most 64 KiB. Otherwise angreal stops at start, naming the file and
the reason, rather than starting with no prompt, the default one or part of the file. angreal
reads the file itself: naming it does not let the model or its tools read anything in its folder.

## Letting the model write files

`write_file` creates a file, or replaces one whole, inside `paths.writable`. It is off by default.
To turn it on, grant a folder and enable the tool:

```toml
[paths]
writable = ["~/notes/drafts"]

[tools]
enabled = ["read_file", "list_dir", "search_files", "jq_read", "write_file"]
```

- **You are asked before every write.** angreal shows a diff of the change: the whole content as
  added lines for a new file, the removed and added lines for an existing one. If parent folders
  are missing, the prompt lists the ones it will create. Only `y` or `yes` lets the write go ahead.
  Any other answer, Ctrl-C or end of input leaves the file exactly as it was, and the model is
  told you declined. Control characters and terminal escapes in the content are shown as
  `\x1b`-style escapes, so the content cannot hide or rewrite lines of the diff.
- **Writes run without asking only if you say so.** That takes `write_file = "auto"` under
  `[tools.permissions]`. Leaving the permission out means every write asks.
- **Only inside the writable folders.** A path that uses `..`, an absolute path, or a symlink to
  reach outside them is refused. So is a path in a readable folder that is not writable. Missing
  parent folders are created only inside a writable folder.
- **Nothing is deleted.** A path that names a folder, or a symlink, is refused instead of
  replaced. The new content goes to a temporary file next to the target first, and only then
  takes the target's place, so a write that fails partway leaves the original as it was.
  A replaced file keeps its permissions. A read-only file is refused rather than replaced.
- **What you approved is what is written.** If the file changes between the diff and your yes,
  the write is refused. A path containing control or formatting characters is refused too, so the
  path shown in the prompt cannot fake lines of the diff. The prompt shows the path cleaned, which
  is the file that is written.
- **Text only, and capped.** Content containing a NUL byte is refused. So is content over
  `limits.max_write_bytes`, and replacing a file over that size or a binary file, because its diff
  could not be shown.

Every write is in the audit log with its decision: `confirmed`, `declined`, `auto`, or `refused`.
`refused` means the write failed one of the checks above. Usually you were not asked at all. If you
were asked, the target changed between the diff and your answer, and nothing was written.

## Letting the model edit JSON files

`jq_edit` changes part of an existing JSON file inside `paths.writable`. The model sends only the
path and a [jq](https://jqlang.org) filter, such as `.title = "New title"` or `del(.labels[2])`;
angreal runs the filter and writes the result, so the model never retypes the file. It is off by
default. To turn it on, grant a folder and enable the tool:

```toml
[paths]
writable = ["~/notes/data"]

[tools]
enabled = ["read_file", "list_dir", "search_files", "jq_read", "jq_edit"]
```

- **You are asked before every edit.** One call changes one file and asks once, with a diff, as for
  `write_file`. Only `y` or `yes` lets it go ahead, and what the diff showed is what is written, even
  for a filter that uses `now`. If the file changes between the diff and your yes, the edit is
  refused. Edits run without asking only with `jq_edit = "auto"` under `[tools.permissions]`.
- **Only existing files inside the writable folders.** The path rules are those of `write_file`,
  except that a file that does not exist is refused and nothing is created. The file is replaced in
  one step, so an edit that fails partway leaves the original as it was.
- **The filter must return the whole changed document.** A filter that fails, returns no value or
  several, or returns another type than the file holds (as `.title` on an object does) is refused.
  So is a filter that changes nothing.
- **The layout is kept.** A file on one line, or with one value to a line indented by 2 spaces, 4
  spaces or a tab, keeps its layout, and lines the filter did not change keep every byte. For a
  one-line file the diff shows both versions indented and says that the file stays on one line. A
  file in any other layout is refused: short arrays kept on one line in an indented file, say, or
  CRLF line ends.
- **What it refuses to edit.** A file that is not valid JSON or not UTF-8, one that holds more than
  one JSON value, and one where an object has the same key twice, because jq would drop one of them.
  Also one with half of a surrogate pair in a string, which jq cannot keep, and one with different
  numbers that jq reads as the same one, because the edit could change the wrong one.
- **Limits.** The file and the result may be at most 8 MB each, whatever `limits.max_write_bytes`
  says. A change that removes and adds more than 4000 lines is refused as too large to show, with
  `"auto"` too, and so is one that changes many places among very many repeated lines. jq is stopped
  after 10 seconds.
- **A file the model may not read stays unread.** Where a writable file is not also inside
  `paths.readable`, jq's own error is not passed to the model, because a filter can put the file's
  content in it. The model still learns whether each edit was made or why it was refused, so it can
  find out a little about such a file by trying filters.
- **The filter reaches nothing else.** As with `jq_read`, jq opens no other file and sees none of
  angreal's environment variables, and a filter that starts with a comment or a `module`, `import`
  or `include` directive is refused.

Every edit is in the audit log with its path, its filter and its decision, as for `write_file`.
`refused` also covers a jq that is missing or was stopped.

## Web search

`web_search` sends the model's query to the SearXNG instance at `web_search.url`, as
`<url>/search?q=<query>&format=json`, and returns up to as many results as fit in
`limits.max_tool_output_bytes`, each as a title, a link and a snippet. When results are left out,
the model is told how many fit. It runs without asking by default; set
`tools.permissions.web_search` to `"confirm"` to approve each search, or `"deny"` to keep it from
the model entirely.

- **Only the address you set is contacted.** No proxy from `HTTP_PROXY` or `HTTPS_PROXY` is used
  and no redirect is followed, so set the address SearXNG answers at directly.
  The address may not contain a user name or password: it is shown at start and in the errors
  the model and the audit log see.
- **SearXNG must serve JSON.** Its default settings serve HTML only; add `json` to `search.formats`
  in its `settings.yml`. If you don't, SearXNG answers 403 and the model is told why.
- **Failures don't end the session.** If the instance can't be reached, takes more than 15 seconds,
  or answers with an error, the model gets an error saying so and carries on.
- **Results are data.** They reach the model only as the tool's result, never as your message or
  the system prompt. Each title and snippet is put on a single line and shortened, so a result
  cannot pose as another one. Results can still say anything; the system prompt should tell the
  model to treat them as data, as the default one does for every tool.

## Long conversations

Every request sends the whole conversation, so it grows with each turn, and a local model slows
down, or its server runs out of memory, well before the model's nominal context limit.
`limits.token_budget` is the size, in tokens, past which angreal warns you: after every reply that
leaves the conversation past it, angreal prints its size and the budget. angreal never drops or
shortens earlier messages without your say. To start a fresh conversation, press Ctrl-D and start
angreal again.

With the warning, angreal offers to compact the conversation: to replace its older turns with a
summary the model writes. A turn is one of your messages and everything after it up to your next
one, tool calls and their results included, so a tool call is never parted from its result. The
system prompt and the most recent turns (`compaction.keep_turns`, 4 by default) are kept word for
word; only turns older than those are replaced. Compaction runs only if you answer `y` or `yes`;
any other answer, end of input or Ctrl-C leaves the conversation as it is. When no turn is older
than the kept ones, angreal says there is nothing to compact and asks nothing.

The summary is written by the same model in a request of its own, with an instruction built into
angreal and no tools offered, so summarising cannot run a tool. Only the model's answer is used,
never its reasoning. The summary takes the place of the older turns as a message from the model
(the `assistant` role), opened by a line saying it is a summary of earlier turns that may restate
file or web content; it is never added to the system prompt. If the summary fails — a server error,
Ctrl-C, cut off at `backend.max_tokens`, empty, a request for tools, or not smaller than what it
would replace — the conversation is left exactly as it was and angreal says why. After a
compaction angreal says how many turns it replaced and the conversation's size before and after;
the size after is always an estimate, until the next reply measures it.

Each compaction is written to the audit log (`"event": "compaction"`, `"decision": "confirmed"` for
your yes, with the summary and how many messages and turns it replaced) and to the transcript,
before the conversation changes. Nothing already in either is changed. The messages a summary
replaced stay in the transcript, the only place they are kept: the audit log holds tool calls and
compactions, not the conversation. With transcripts turned off, a compaction leaves no copy of the
turns it replaced.

A later compaction summarises the earlier summary along with the turns after it, so its count of
turns includes the ones the earlier summary stood for.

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
(`"type": "session"`, `"role": "angreal"`) records when the session started, the model the settings
name, the models the server listed at start (`server_models`), the server's address, and, for a
resumed session, the transcript it carries on (`resumed_from`). Then, in order, each `"type": "message"` line holds a message of the
conversation (system prompt, your messages, the model's replies with any tool calls it asked for
and the model the server says produced them, and each tool result as the model received it), and
each `"type": "tool_call"` line holds a tool call's arguments and the decision taken on it (`auto`,
`confirmed`, `declined`, `denied`, `refused`, `unknown`, `over_limit`). A `"type": "compaction"`
line (`"role": "angreal"`) records that the oldest `replaced_messages` messages after the system
prompt, making up `replaced_turns` turns, were replaced by the summary in `content`, sent as a
message of the role in `summary_role`. The count is of the conversation as it stood then, so after
an earlier compaction it starts with that compaction's summary. The messages it replaced stay in
the transcript above it. A resumed session that carried a summary over records it as a compaction
replacing no messages, before the rest of the loaded conversation.
Every line has a `time` and says which `role` or `tool` it belongs to. Model reasoning is not recorded: it is never part of the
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
machine, [`contrib/claude-code/`](contrib/claude-code/) has what keeps it from reading transcripts,
[memory](#memory) and the [audit log](#reading-the-audit-log) in any project. The audit log is
included because it records every tool call and result: file contents, web pages, saved and recalled
notes.

1. Copy `angreal-transcript-guard.py` to `~/.claude/hooks/`.
2. Merge `settings-snippet.json` into `~/.claude/settings.json`. Its `Read` deny rules cover Claude
   Code's file tools. Its `PreToolUse` hook refuses Read, Grep, Glob and NotebookEdit calls on the
   audit log, inside the transcript or memory folder, or over a folder that holds any of them, and
   shell commands (`cat`, `head`, `jq`, `grep`, `cp` and the like) that
   name it, the state folder around it, or `XDG_STATE_HOME`, or that run from inside it. It also
   refuses `angreal sessions`, `angreal resume` and `angreal memory`, which print text from
   transcripts and memory. A path
   written as a glob, with braces or through a variable is expanded as the shell would expand it
   before it is checked. A bracket with a backwards range, such as `[ABC-809]`, matches no character,
   as in the shell, so a commit message carrying such a reference is not refused. The hook command ends in `|| exit 2`, because Claude Code blocks a call
   only on exit status 2: a guard that fails or cannot start then refuses rather than letting the
   call through.

**If you installed the guard before it covered the audit log (or memory), copy
`angreal-transcript-guard.py` to `~/.claude/hooks/` again and merge the snippet again.** An installed
copy does not update itself.

If `log_file` moves the audit log, the hook reads the new place from `settings.toml` and guards it
as well as the default one:

- If the hook cannot read the settings file or its `log_file` line, a moved log is **not** covered;
  the default places still are.
- Write `log_file` as an absolute or `~/` path. A relative one depends on the folder angreal was
  started in, which the hook cannot know, so it refuses any file whose path ends the same way, and a
  search only when it starts from the folder the path is relative to.
- Give the log a folder of its own. A Grep or Glob over any folder that holds it is refused, so a log
  inside a project stops Claude Code from searching that project.
- A shell command that names only the folder of a moved log (`grep -r` over it, say) is not caught.
- The deny rules cover only the default place. Add one for the new place: `Read(~/path)` below your
  home folder, `Read(//path)` for any other absolute path.

If you set `XDG_STATE_HOME`, add deny rules for that folder as well. The hook sees `XDG_STATE_HOME`
and `XDG_CONFIG_HOME` only if Claude Code is started with them set. The hook works on a
command's words, so a command that reaches the folder without naming it (a `find` over your home
folder, say) is not caught. Claude Code's sandbox (`sandbox.filesystem.denyRead`) is what closes
that. None of this stops you from reading your own transcripts, notes or audit log.

## Resuming a session

`angreal sessions` lists the saved sessions in the transcript folder, newest first. Each line
gives the session's id (its transcript's file name without `.jsonl`), when it started in local
time, the model it ran on, the opening of its first message and how many messages a resume loads;
a compacted session says so, and how many of its first turns the summary stands for. A file
in the folder that is not a readable angreal transcript is listed as `unreadable`, with the reason,
and a transcript with a damaged entry is marked `damaged at line N`. A transcript whose file name
does not end in `.jsonl` is shown with the command that resumes it by its location. Listing needs neither the
settings file nor the model server.

`angreal resume ID` carries on a session, named by its id from the list. `angreal resume PATH`
takes a transcript's location instead: any argument with a `/` in it or ending in `.jsonl`, taken
from the folder angreal is started in when it is relative. The model is sent the earlier
conversation as it was recorded, except for notes you have since forgotten (below), each message
with its role: a tool result from the transcript
stays a tool result, so a file or web page read earlier is never turned into your words or into
system text. Where the session was compacted, the model is sent the conversation as the latest
compaction left it, the summary and the turns kept after it; the turns the summary replaced stay in
the transcript but are not sent. Before the first prompt angreal says which transcript it loaded and how many messages,
and also:

- **No recorded tool call is run again.** A call the transcript shows with no result (a session
  ended mid-call) is answered with a result saying it was not run again, and angreal tells you how
  many there were.
- **What the session may do comes from the current settings.** Tools, permissions, readable and
  writable folders, limits and the system prompt are the settings', never the transcript's. A tool
  the settings do not enable is refused, even if the model used it earlier. If the transcript's
  system prompt differs, angreal says which one is in force.
- **A different model is told.** If the transcript was recorded with another model than the
  settings name, angreal says so and carries on with the settings' model. With no model in the
  settings, it says so unless the server lists just the one model the transcript was recorded with.
- **A forgotten note is left out.** If the session saved or recalled a note that is no longer in
  the memory file (see [Memory](#memory)), the note's text is taken out of the `remember` call and
  of the `recall` result, and the model is told in its place that you removed it. Other notes in
  the same result are sent word for word. angreal names the notes left out by id. This holds with
  memory on or off. If the memory file cannot be read or is damaged, every note that cannot be
  found in it is left out, the model is told it could not be checked, and angreal says why. A
  `remember` call with no recorded result (a session killed as it saved) may have saved a note
  whose id is not known: its text is sent only if a note with that text is in memory, and is
  otherwise left out as the note `unidentified`. What cannot be picked out reliably is
  sent as recorded: a summary of turns that held the note, and messages,
  yours or the model's, that repeat its words. angreal says when that may be so, and when it
  cannot tell because an earlier transcript behind a summary cannot be read.
- **A damaged transcript is told.** If an entry is damaged or cut off, angreal names its line and
  loads only the entries before it. An id or location that does not exist, cannot be read, or is
  not an angreal transcript is refused with a message saying which, and no session starts.

Text taken from a transcript, in the list or while resuming, has control characters and terminal
escapes shown as escapes. Listing and resuming only read a transcript: it is never changed, moved
or deleted. A resumed session is saved as a new transcript whose first line names the one it
carries on (`resumed_from`) and which starts with the loaded conversation as the model is sent it
(without the text of forgotten notes), so it can itself be
resumed. With transcripts turned off, a session can still be resumed and nothing new is written.

A resumed conversation is as long as the saved one, so it can start out past `limits.token_budget`
(see "Long conversations"); angreal warns after the first reply. Ollama may drop the oldest part of
a prompt longer than the model's context without an error.

## Memory

With `[memory] enabled = true`, the model gets two tools:

- `remember` saves a short note (at most 1024 bytes) for later sessions: a fact about you, a
  preference, a conclusion. It asks you first, showing the note, who it says the text came from
  (you, a tool result, or the model itself) and which tools had returned output earlier in the
  session, including the tools of a resumed conversation (and `summary of earlier turns` where it
  opens with one, since that summary may restate any tool result it replaced). A note saved after `recall` also names
  `recall` and the tools the recalled notes were saved after, so a recalled web page's text saved
  again as "said by you" still shows where it came from. Line breaks in a note are shown written
  out as `\n`, here and wherever a note is shown, so a note cannot pass for another line. Once
  saved, angreal prints the note and its id. Set `remember = "auto"` under
  `[tools.permissions]` to save without asking; each note is still printed.
- `recall` looks notes up by their words (a word of four letters or more also finds words it
  begins, and close forms such as "prefers" and "preferences"); with no words it returns the newest
  notes. It returns at most `max_recall_bytes` of notes, whole notes only, and says how many it
  left out. The smallest value accepted, 3072, holds the longest note `remember` can save. The result reaches the model as a tool result, headed as recalled memory and not
  instructions, with each note's source, so text from a file or web page is not passed off as
  something you said. It is recorded in the transcript like any tool result, and counts toward the
  conversation size the token budget warning reads.

The model decides when to call `recall`. Its description asks it to at the start of a conversation
and whenever a question may depend on something said before; a model that does not can be asked
("what do you remember about me?").

Memory is off by default. With it off, angreal writes nothing to memory, creates no memory
folder, and reads the memory file only when you resume a session that saved or recalled a note, to
check the note is still there. No extra model or server is involved: notes are plain text matched by
keyword, so a question worded unlike the note can miss it.

Notes are kept in the `memory` folder of angreal's state folder (`memory/memory.jsonl` beside
`transcripts/`), readable only by you. There is **one memory, shared by every session whatever
folder angreal is started in**: a note saved in a session over one project can be recalled in a
session started in another, even though that session cannot read the first project's files.
**A note can be as sensitive as anything the session read**, since the model can save what a file
or page said.

```sh
angreal memory list            # every note: id, when, who it came from, its session, its text
angreal memory forget 3fa2c1d9 # remove one note by its id
```

Neither command needs the model server or reads the settings, and both work with memory off.
`forget` rewrites the memory file without the note, so its text no longer appears in the memory
folder; a temporary copy left by a `forget` that was killed part-way is removed by the next one. Only you remove notes: the model cannot, and angreal never drops one on its own. The
transcript and the audit log keep their record of the session that saved or recalled a note;
forgetting it does not change them, so both files still hold its text. **Resuming such a session
leaves the note out** and tells the model that you removed it, but a summary of turns that held the
note, and messages that repeat its words, are still sent (see
[Resuming a session](#resuming-a-session)). `forget` says so when it removes a note.

If the memory file cannot be read or written, or holds a line angreal cannot read (cut off, say),
angreal says what failed and where, and the session goes on without memory. A damaged file is left
exactly as it is; `angreal memory list` shows the notes before the bad line and names it, so you can
repair it by hand.

## Reading the audit log

The audit log holds every tool call and its result, and keeps the text of a note after you forget
it. It is [kept from Claude Code](#keeping-transcripts-from-claude-code) like the transcripts, so run
these in a terminal of your own:

```sh
jq . ~/.local/state/angreal/audit.jsonl
jq 'select(.decision != "auto")' ~/.local/state/angreal/audit.jsonl
jq 'select(.event == "compaction")' ~/.local/state/angreal/audit.jsonl
```

## Development

```sh
go test -race ./...
golangci-lint run
python3 -I -m unittest discover -s contrib/claude-code   # the transcript, memory and audit log guard
```

## License

MIT — see [LICENSE](LICENSE).
