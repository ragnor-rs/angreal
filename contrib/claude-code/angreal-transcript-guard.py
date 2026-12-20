#!/usr/bin/env python3
"""A Claude Code PreToolUse hook that keeps angreal's transcripts from Claude Code.

angreal saves every session with a local model as a transcript in
$XDG_STATE_HOME/angreal/transcripts, or ~/.local/state/angreal/transcripts.
A transcript holds the whole conversation and everything the model read, so
it must never reach a hosted model. A Read deny rule in Claude Code's settings
covers its file tools, and Grep and Glob only as a best effort. A shell command
is not covered at all, so this hook refuses:

- a shell command that names the transcript folder, or angreal's state folder
  or the state directory around it, in any of the usual spellings (~, $HOME,
  ${XDG_STATE_HOME}, an absolute path, any letter case, quoted or escaped);
- a shell command run from inside angreal's state folder;
- a Read, Grep, Glob or NotebookEdit call whose path is inside the transcript
  folder, or whose search root holds it.

It works on the text of the call, so a command that builds the path from
pieces it never names (for example a `find` over the home folder) is not
caught. Claude Code's sandbox (sandbox.filesystem.denyRead) is what closes
that.

The hook reads the call as JSON on stdin and refuses with exit status 2,
giving its reason on stderr, which Claude Code shows. Anything it cannot read
is refused too. Standard library only.
"""

import json
import os
import re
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


def canonical(path):
    """A path as the file system sees it, compared without regard to case,
    since the default macOS file system ignores it."""
    return os.path.normcase(os.path.realpath(path)).lower()


def within(path, folder):
    path, folder = canonical(path), canonical(folder)
    return path == folder or path.startswith(folder.rstrip(os.sep) + os.sep)


def normalise(text):
    """Text with quoting, escapes and doubled slashes taken out, lower case."""
    text = re.sub(r"[\"'\\`]", "", text)
    text = re.sub(r"/+", "/", text)
    return text.lower()


def named_in_text(text):
    """The reason text names angreal's state, or None."""
    t = normalise(text)
    words = set(re.findall(r"[a-z0-9_.-]+", t))
    if "xdg_state_home" in t:
        return "it names XDG_STATE_HOME, which holds angreal's state folder"
    for fragment in (".local/state", "state/angreal", "angreal/transcripts"):
        if fragment in t:
            return "it names " + fragment
    for folder in state_dirs():
        literal = normalise(folder)
        if literal in t:
            return "it names " + folder
    if ".local" in words and "state" in words:
        return "it names .local and state, which lead to angreal's state folder"
    if "angreal" in words and "transcripts" in words and words & {"cd", "pushd"}:
        return "it changes into a folder and names angreal and transcripts"
    return None


def refusal_for_bash(tool_input, cwd):
    command = tool_input.get("command")
    if not isinstance(command, str):
        return "the command could not be read"
    if cwd and any(within(cwd, d) for d in state_dirs()):
        return "it runs inside angreal's state folder"
    return named_in_text(command)


def refusal_for_file_tool(tool_input, cwd):
    transcripts = [os.path.join(d, "transcripts") for d in state_dirs()]
    base = cwd or os.getcwd()
    paths = [tool_input.get(k) for k in PATH_KEYS if isinstance(tool_input.get(k), str)]
    if not paths:
        paths = [base]  # Grep and Glob search the working folder by default
    for p in paths:
        full = os.path.join(base, os.path.expanduser(p))
        for t in transcripts:
            if within(full, t):
                return "its path is inside angreal's transcript folder"
            if within(t, full):
                return "it searches a folder that holds angreal's transcript folder"
    for key in ("pattern", "glob"):
        value = tool_input.get(key)
        if isinstance(value, str):
            reason = named_in_text(value)
            if reason:
                return reason
    return None


def main():
    try:
        call = json.load(sys.stdin)
        tool = call.get("tool_name", "")
        tool_input = call.get("tool_input") or {}
        cwd = call.get("cwd") or ""
    except (ValueError, AttributeError) as err:
        print(f"angreal-transcript-guard: refused: the hook input could not be read ({err})", file=sys.stderr)
        return 2
    if tool == "Bash":
        reason = refusal_for_bash(tool_input, cwd)
    elif tool in FILE_TOOLS:
        reason = refusal_for_file_tool(tool_input, cwd)
    else:
        reason = None
    if reason is None:
        return 0
    print(
        f"angreal-transcript-guard: refused: {reason}. angreal transcripts "
        "hold conversations with a local model and are kept from Claude Code; "
        "a person reads them outside it.",
        file=sys.stderr,
    )
    return 2


if __name__ == "__main__":
    sys.exit(main())
