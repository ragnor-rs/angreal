#!/usr/bin/env python3
"""A Claude Code PreToolUse hook that keeps angreal's transcripts, memory and audit log from Claude Code.

angreal saves every session with a local model as a transcript in
$XDG_STATE_HOME/angreal/transcripts, or ~/.local/state/angreal/transcripts,
and, with memory on, keeps notes from those sessions in the memory folder
beside it. Its audit log, audit.jsonl beside them unless log_file in angreal's
settings moves it, records every tool call and result. All three hold
conversation content and what the model read, so they
must never reach a hosted model. A Read deny rule in Claude Code's settings
covers its file tools, and Grep and Glob only as a best effort. A shell command
is not covered at all, so this hook refuses:

- a shell command that names the transcript folder, or angreal's state folder
  or the state directory around it, in any of the usual spellings (~, $HOME,
  ${XDG_STATE_HOME}, an absolute path, any letter case, quoted or escaped);
- a shell command with a word that, expanded as the shell would (variables,
  ~, braces, globs, relative to the working folder), is a path inside
  angreal's state folder or a folder below the home folder that holds it.
  A bracket is read as the shell reads it, whatever Python runs the hook: a
  leading ! or ^ negates, a quoted or escaped character is a plain one, and
  a backwards range such as C-8 in [ABC-809] matches no character, so a word
  that matches nothing stays plain text. A bracket holding a character class
  such as [:alpha:] is taken to match anything there, never less;
- a shell command run from inside angreal's state folder;
- a shell command that runs `angreal sessions` or `angreal resume`, which
  print text from transcripts: the first message of each session, and the
  notices of the one resumed; or `angreal memory`, which prints notes;
- a shell command that names a moved audit log, by its path, by a word that
  expands to it, or by its name after changing into its folder;
- a Read, Grep, Glob or NotebookEdit call whose path is the audit log or
  inside the transcript or memory folder, or whose search root holds any of
  them. The fixed start of a Glob pattern counts as a search root.

log_file is read from settings.toml in ~/.config/angreal, and in
$XDG_CONFIG_HOME/angreal when that is set. Settings that are missing or cannot
be read name no moved log; the default places are guarded whatever they say. A
relative log_file is taken from the folder angreal was started in, which the
guard cannot know, so any file whose path ends in it counts as the log.

It works on the text of the call, so a command that builds the path from
pieces it never names (for example a `find` over the home folder), or names
only the folder a moved audit log is in, is not caught. Claude Code's sandbox
(sandbox.filesystem.denyRead) is what closes that.

The hook reads the call as JSON on stdin and refuses with exit status 2,
giving its reason on stderr, which Claude Code shows. Anything it cannot read,
and any failure of its own, is refused too: Claude Code blocks a call only on
exit status 2, so the hook command is run as `... || exit 2`, which also
refuses when the interpreter cannot be started. A call that takes too long to
check before the hook's timeout is refused for the same reason. Standard library only.
"""

import functools
import glob
import json
import os
import re
import signal
import sys

FILE_TOOLS = ("Read", "Grep", "Glob", "NotebookEdit")
PATH_KEYS = ("file_path", "path", "notebook_path")


def state_dirs():
    """angreal's state folders: under ~/.local/state, and under XDG_STATE_HOME
    when it is set, since angreal may run with either."""
    home = os.path.expanduser("~")
    roots = [os.path.join(home, ".local", "state")]
    xdg = os.environ.get("XDG_STATE_HOME", "")
    if xdg:
        roots.append(xdg)
    return [os.path.join(r, "angreal") for r in roots]


@functools.lru_cache(maxsize=None)
def canonical(path):
    """A path as the file system sees it, compared without regard to case,
    since the default macOS file system ignores it."""
    return os.path.normcase(os.path.realpath(path)).lower()


def within(path, folder):
    path, folder = canonical(path), canonical(folder)
    return path == folder or path.startswith(folder.rstrip(os.sep) + os.sep)


# A log_file line in angreal's settings, its value in any of TOML's four string
# forms. The hook may run on a Python older than tomllib (3.11), and this one
# key is all it needs, so the rest of the file is not parsed: settings broken
# elsewhere still name their log.
LOG_FILE = re.compile(
    r"""^[ \t]*(?i:log_file|"log_file"|'log_file')[ \t]*=[ \t]*"""  # angreal takes keys in any letter case
    r'''(?:"""\n?(?P<basic3>(?:[^"\\]|\\.|"(?!""))*)"""'''
    r"""|'''\n?(?P<literal3>.*?)'''"""
    r'''|"(?P<basic>(?:[^"\\\n]|\\[^\n])*)"'''
    r"""|'(?P<literal>[^'\n]*)')""",
    re.MULTILINE | re.DOTALL,
)
MAX_SETTINGS = 1 << 20
TOML_ESCAPES = {"b": "\b", "t": "\t", "n": "\n", "f": "\f", "r": "\r", "e": "\x1b", '"': '"', "\\": "\\"}


def toml_unescape(text):
    """A basic TOML string's value. A bad escape is a ValueError."""

    def one(m):
        code = m.group(1)
        if len(code) > 1:
            return chr(int(code[1:], 16))
        if code not in TOML_ESCAPES:
            raise ValueError("bad escape")
        return TOML_ESCAPES[code]

    return re.sub(r"\\(u[0-9a-fA-F]{4}|U[0-9a-fA-F]{8}|x[0-9a-fA-F]{2}|.)", one, text, flags=re.DOTALL)


def log_settings():
    """Every log_file value in angreal's settings files. A file or value that
    cannot be read is skipped, never an error: one here would refuse every
    call."""
    folders = [os.path.join(os.path.expanduser("~"), ".config")]
    xdg = os.environ.get("XDG_CONFIG_HOME", "")
    if xdg:
        folders.append(xdg)
    values = []
    for folder in folders:
        path = os.path.join(folder, "angreal", "settings.toml")
        if not os.path.isfile(path):  # opening a FIFO would wait for a writer
            continue
        try:
            with open(path, encoding="utf-8", errors="replace") as f:
                text = f.read(MAX_SETTINGS)
        except OSError:
            continue
        for m in LOG_FILE.finditer(text):
            value = m.group(m.lastgroup)
            try:
                if m.lastgroup.startswith("basic"):
                    value = toml_unescape(value)
                os.fsencode(value)
            except (ValueError, OverflowError):
                continue
            if value and "\0" not in value:
                values.append(value)
    return values


@functools.lru_cache(maxsize=None)
def audit_logs():
    """Where angreal's audit log can be: the full paths, and the endings a
    relative log_file gives. A moved log adds to the default places, since the
    old file stays behind."""
    paths = [os.path.join(d, "audit.jsonl") for d in state_dirs()]
    endings = []
    for value in log_settings():
        if value == "~" or value.startswith("~/"):
            value = os.path.join(os.path.expanduser("~"), value[1:].lstrip("/"))
        elif value.startswith("~"):
            continue  # angreal refuses another user's home
        if os.path.isabs(value):
            if not os.path.isdir(value):  # a folder cannot be the log
                paths.append(os.path.normpath(value))
            continue
        parts = os.path.normpath(value).split(os.sep)
        while parts and parts[0] in (os.curdir, os.pardir):
            parts.pop(0)
        if parts:
            endings.append(os.path.join(*parts))
    return tuple(paths), tuple(endings)


def is_log(path):
    paths, endings = audit_logs()
    real = canonical(path)
    if any(real == canonical(log) for log in paths):
        return True
    if not endings or not os.path.isfile(path):
        return False
    spelled = (real, os.path.normpath(path).lower())
    return any(p.endswith(os.sep + e.lower()) for p in spelled for e in endings)


def holds_log(folder):
    paths, endings = audit_logs()
    return any(within(log, folder) for log in paths) or any(os.path.isfile(os.path.join(folder, e)) for e in endings)


# What may stand around a path for the text to name that path and not a longer
# one: build/tmp/a.log and /tmp/a.log.txt do not name /tmp/a.log. A path may
# follow a one-letter option directly (-f/tmp/a.log).
PATH_STARTS = r"(?:(?<![\w.~}/$-])|(?<=\s-\w))"
PATH_ENDS = r"(?![\w-]|\.\w)"


def names_log(text):
    """Whether normalised text spells the audit log's path."""
    if "angreal/audit.jsonl" in text:
        return True
    home = os.path.expanduser("~")
    for log in audit_logs()[0]:
        spellings = [log]
        if log.startswith(home.rstrip(os.sep) + os.sep):
            rest = log[len(home.rstrip(os.sep)):]
            spellings += ["~" + rest, "$home" + rest, "${home}" + rest]
        if any(re.search(PATH_STARTS + re.escape(normalise(s)) + PATH_ENDS, text) for s in spellings):
            return True
    return False


def normalise(text):
    """Text with quoting, escapes and doubled slashes taken out, lower case."""
    text = re.sub(r"[\"'\\`]", "", text)
    text = re.sub(r"/+", "/", text)
    return text.lower()


def named_in_text(text):
    """The reason text names angreal's state, or None."""
    t = normalise(text)
    words = set(re.findall(r"[a-z0-9_.-]+", t))
    if names_log(t):
        return "it names angreal's audit log"
    if "xdg_state_home" in t:
        return "it names XDG_STATE_HOME, which holds angreal's state folder"
    for fragment in (".local/state", "state/angreal", "angreal/transcripts", "angreal/memory"):
        if fragment in t:
            return "it names " + fragment
    for folder in state_dirs():
        literal = normalise(folder)
        if literal in t:
            return "it names " + folder
    if ".local" in words and "state" in words:
        return "it names .local and state, which lead to angreal's state folder"
    # The repository's own memory package is not the memory folder, so its
    # path does not count as naming memory.
    package_free = set(re.findall(r"[a-z0-9_.-]+", re.sub(r"internal/memory\b", " ", t)))
    for sub, named in (("transcripts", words), ("memory", package_free)):
        if "angreal" in named and sub in named and named & {"cd", "pushd"}:
            return f"it changes into a folder and names angreal and {sub}"
    return None


# angreal run as `angreal sessions`, `angreal resume` or `angreal memory`: by any path, at the
# start of a command or after a shell separator, behind variable assignments
# and the wrappers that run the next word (env, time, nohup, a shell's -c and
# the like) with their options; or `go run` of any package with sessions,
# resume or memory after it, since the package may be angreal's under any path.
RUNS_ANGREAL = re.compile(
    r"(?:^|[;&|(\n])\s*"
    r"(?:(?:[a-z_][a-z0-9_]*=\S*|env|time|nohup|exec|command|nice|sudo|xargs|(?:ba|z)?sh|-\S+|\d+)\s+)*"
    r"(?:\S*/)?angreal/?\s+(?:sessions|resume|memory)\b"
    r"|\bgo\s+run\s+(?:-\S+\s+)*\S+\s+(?:sessions|resume|memory)\b"
)


def runs_angreal_on_transcripts(text):
    """The reason text runs an angreal command that prints transcript text,
    or None."""
    if RUNS_ANGREAL.search(normalise(text)):
        return "it runs angreal sessions, angreal resume or angreal memory, which print text from transcripts or memory"
    return None


MAX_EXPANSIONS = 1000


def expand_braces(word):
    """The words a shell's brace expansion makes of word, innermost first."""
    out, todo = [], [word]
    while todo and len(out) + len(todo) <= MAX_EXPANSIONS:
        w = todo.pop()
        m = re.search(r"\{([^{}]*,[^{}]*)\}", w)
        if not m:
            out.append(w)
            continue
        todo.extend(w[: m.start()] + part + w[m.end():] for part in m.group(1).split(","))
    return out + todo


# A glob character the command quotes or escapes is a plain character to the
# shell. shell_paths swaps each for a private mark before it takes the quotes
# and escapes out, so the bracket reading below can still tell them apart.
QUOTABLE = "[]!^-*?"
MARK = {c: chr(0xE000 + i) for i, c in enumerate(QUOTABLE)}
UNMARK = {m: c for c, m in MARK.items()}
# A marked character outside a bracket, written so glob matches it as itself.
AS_ITSELF = {MARK["["]: "[[]", MARK["*"]: "[*]", MARK["?"]: "[?]"}


def mark_quoted(command):
    """command with each quoted or escaped glob character swapped for its mark."""

    def quoted(m):
        return "".join(MARK.get(c, c) for c in m.group(0))

    text = re.sub(r"\"(?:[^\"\\]|\\.)*\"|'[^']*'", quoted, command)
    return re.sub(r"\\(.)", lambda m: "\\" + MARK.get(m.group(1), m.group(1)), text)


def unmark(text):
    return "".join(UNMARK.get(c, c) for c in text)


def bracket(body):
    """A bracket expression with the given body (the text between [ and ]),
    rewritten so Python's glob matches what a shell's would, or None when it
    matches no character.

    A shell negates with a leading ! or ^, and a range whose end sorts before
    its start matches nothing, end points included. Python's fnmatch reads ^
    as a plain character, and before 3.10.5 fails on a backwards range. So
    the members are read here and written back in an order fnmatch reads
    the same way in every version: ] first, a literal - first or last,
    never ! or ^ first unless negating, and no range starting on any of them.
    A quoted or escaped character (a mark) is always a plain member."""
    negated = body[:1] in ("!", "^")
    if negated:
        body = body[1:]
    singles, ranges = [], []
    i = 0
    while i < len(body):
        if i + 2 < len(body) and body[i + 1] == "-":
            start, end = unmark(body[i]), unmark(body[i + 2])
            i += 3
            if start > end:
                continue
            if start in "]-!^":
                singles.append(start)
                start = chr(ord(start) + 1)
            if start == end:
                singles.append(start)
            elif start < end:
                ranges.append(start + "-" + end)
        else:
            singles.append(unmark(body[i]))
            i += 1
    if not singles and not ranges:
        return "?" if negated else None
    plain = [c for c in dict.fromkeys(singles) if c not in "]-!^"]
    lead = [c for c in "^!" if c in singles]
    if "]" in singles:
        parts = ["]"] + plain + ranges + lead + (["-"] if "-" in singles else [])
    elif "-" in singles:
        parts = ["-"] + plain + ranges + lead
    else:
        parts = plain + ranges + lead
    text = "".join(parts)
    if not negated and text == "!":
        return "!"  # one literal !, which needs no bracket
    return "[" + ("!" if negated else "") + text + "]"


def shell_glob(component):
    """One slash-separated piece of a glob with each bracket rewritten by
    bracket(), or None when a bracket in it matches nothing."""
    out, i, n = [], 0, len(component)
    while i < n:
        c = component[i]
        if c != "[":
            out.append(AS_ITSELF.get(c, UNMARK.get(c, c)))
            i += 1
            continue
        last = component.rfind("]")
        if last > i and re.search(r"\[[:=.]", component[i + 1 : last]):
            # A class such as [:alpha:] holds a ] of its own, and the shell's
            # reading of where such a bracket ends is its own. Everything up
            # to the last ] is taken as *, which matches whatever the shell's
            # reading could: the guard may refuse more, never less.
            out.append("*")
            i = last + 1
            continue
        j = i + 1
        if j < n and component[j] in "!^":
            j += 1
        if j < n and component[j] == "]":
            j += 1
        j = component.find("]", j)
        if j < 0:  # no closing ]: the [ is a plain character
            out.append("[[]")
            i += 1
            continue
        rewritten = bracket(component[i + 1 : j])
        if rewritten is None:
            return None
        out.append(rewritten)
        i = j + 1
    return "".join(out)


# One word as the shell splits them, quotes and escapes still in it.
SHELL_WORD = r"(?:\"(?:[^\"\\]|\\.)*\"|'[^']*'|\\.|[^\s;&|()<>\"'\\])+"
CHANGES_FOLDER = re.compile(r"(?:^|[\s;&|({\"'`])(?:cd|pushd)\s+(?:-\S*\s+)*(" + SHELL_WORD + ")", re.DOTALL)
# The command a shell is given as one quoted word: sh -c '...'.
SHELL_COMMAND = re.compile(r"\b(?:ba|z|da|k)?sh\s+(?:-\S+\s+)*-\w*c\s+(\"(?:[^\"\\]|\\.)*\"|'[^']*')", re.DOTALL)
MAX_PATH = 4096


def unquoted(text):
    return re.sub(r"[\"'\\`]", "", text)


def folders_entered(command, cwd):
    """cwd and each folder command changes into, each taken from those before
    it, since which of them the shell is in at any point is not worked out."""
    folders = [cwd]
    for m in CHANGES_FOLDER.finditer(mark_quoted(command)):
        for base in list(folders):
            for path in expand_word(unquoted(m.group(1)), base):
                if path not in folders and os.path.isdir(path):
                    folders.append(path)
    return folders


def shell_paths(command, cwd):
    """Every path the words of command can name, as a shell would expand them:
    quotes and escapes taken out, variables, ~, braces and globs expanded, and
    relative words taken from cwd."""
    marked = mark_quoted(command)
    text = unquoted(marked)
    # A quoted or escaped space is part of its word. The split below ends a
    # word at every space, so such words are added whole.
    words = [w for w in map(unquoted, re.findall(SHELL_WORD, marked)) if re.search(r"\s", w) and len(w) <= MAX_PATH]
    words.extend(re.split(r"[\s;&|()<>]+", text))
    for word in list(words):
        if "=" in word:
            # The shell does not end a word at =, but a ~ after one is expanded
            # (VAR=~/x, --opt=~/x): check each piece and each tail as well.
            pieces = word.split("=")
            words.extend(pieces)
            words.extend("=".join(pieces[k:]) for k in range(1, len(pieces)))
    for word in dict.fromkeys(words):
        if word:
            yield from expand_word(word, cwd)


def expand_word(word, cwd):
    """The paths one unquoted word, its glob characters marked, can name."""
    for w in expand_braces(os.path.expandvars(word)):
        w = os.path.join(cwd, os.path.expanduser(w))
        if not re.search(r"[*?\[]", w):
            yield unmark(w)
            continue
        parts = [shell_glob(p) for p in w.split("/")]
        if None in parts:
            continue  # a bracket matching nothing: the word names no path
        yield from glob.glob("/".join(parts))[:MAX_EXPANSIONS]


def reaches_state(path):
    """The reason path reaches angreal's state folder, or None: it lies inside
    the folder, or is a folder below the home folder that holds it."""
    home = os.path.expanduser("~")
    for folder in state_dirs():
        if within(path, folder):
            return "it names a path inside angreal's state folder"
        if within(folder, path) and within(path, home) and canonical(path) != canonical(home):
            return "it names a folder that holds angreal's state folder"
    return None


def refusal_for_bash(tool_input, cwd):
    command = tool_input.get("command")
    if not isinstance(command, str):
        return "the command could not be read"
    if cwd and any(within(cwd, d) for d in state_dirs()):
        return "it runs inside angreal's state folder"
    reason = named_in_text(command) or runs_angreal_on_transcripts(command)
    if reason:
        return reason
    folders = folders_entered(command, cwd or os.getcwd())
    for m in SHELL_COMMAND.finditer(command):
        inner = m.group(1)[1:-1]
        if m.group(1)[0] == '"':
            inner = re.sub(r"\\([\"\\$`])", r"\1", inner)
        for folder in folders:
            reason = refusal_for_bash({"command": inner}, folder)
            if reason:
                return reason
    for i, folder in enumerate(folders):
        for path in shell_paths(command, folder):
            if i > 0 and not os.path.lexists(path):
                continue  # most words are no path in a folder entered later
            if is_log(path):
                return "it names angreal's audit log"
            reason = reaches_state(path)
            if reason:
                return reason
    return None


GUARDED = (("transcripts", "transcript folder"), ("memory", "memory folder"))


def glob_root(pattern):
    """The fixed start of a Glob pattern: the folder it searches below, or the
    whole pattern when nothing in it is a wildcard."""
    m = re.search(r"[*?\[{]", pattern)
    return pattern[: pattern.rfind("/", 0, m.start()) + 1] if m else pattern


def refusal_for_file_tool(tool, tool_input, cwd):
    guarded = [(os.path.join(d, sub), what) for d in state_dirs() for sub, what in GUARDED]
    base = cwd or os.getcwd()
    paths = [tool_input.get(k) for k in PATH_KEYS if isinstance(tool_input.get(k), str)]
    if not paths:
        paths = [base]  # Grep and Glob search the working folder by default
    if tool == "Glob" and isinstance(tool_input.get("pattern"), str):
        root = os.path.expanduser(glob_root(tool_input["pattern"]))
        paths += [os.path.join(os.path.expanduser(p), root) for p in paths]
    for p in paths:
        full = os.path.join(base, os.path.expanduser(p))
        if is_log(full):
            return "its path is angreal's audit log"
        for folder, what in guarded:
            if within(full, folder):
                return f"its path is inside angreal's {what}"
        held = list(dict.fromkeys(what for folder, what in guarded if within(folder, full)))
        if holds_log(full):
            held.append("audit log")
        if held:
            return "it searches a folder that holds angreal's " + ", ".join(held)
    for key in ("pattern", "glob"):
        value = tool_input.get(key)
        if isinstance(value, str):
            reason = named_in_text(value)
            if reason:
                return reason
    return None


# Claude Code lets a call through when its hook runs past the timeout, 10
# seconds in settings-snippet.json, so a call not checked well before that is
# refused. A timer stops the check wherever it is, a slow glob included.
MAX_SECONDS = 5


class TooLong(Exception):
    pass


def too_long(_signal, _frame):
    raise TooLong


def main():
    try:
        call = json.load(sys.stdin)
        tool = call.get("tool_name", "")
        tool_input = call.get("tool_input") or {}
        cwd = call.get("cwd") or ""
    except (ValueError, AttributeError) as err:
        print(f"angreal-transcript-guard: refused: the hook input could not be read ({err})", file=sys.stderr)
        return 2
    signal.signal(signal.SIGALRM, too_long)
    signal.setitimer(signal.ITIMER_REAL, MAX_SECONDS)
    try:
        if tool == "Bash":
            reason = refusal_for_bash(tool_input, cwd)
        elif tool in FILE_TOOLS:
            reason = refusal_for_file_tool(tool, tool_input, cwd)
        else:
            reason = None
        signal.setitimer(signal.ITIMER_REAL, 0)
    except TooLong:
        reason = "it takes too long to check; split it into smaller calls"
    except Exception as err:  # noqa: BLE001 - any failure refuses: Claude Code blocks only on exit 2
        reason = f"the guard failed ({type(err).__name__}: {err})"
    if reason is None:
        return 0
    print(
        f"angreal-transcript-guard: refused: {reason}. angreal's transcripts, "
        "memory and audit log hold conversations with a local model and what "
        "it read, and are kept from Claude Code; a person reads them outside it.",
        file=sys.stderr,
    )
    return 2


if __name__ == "__main__":
    sys.exit(main())
