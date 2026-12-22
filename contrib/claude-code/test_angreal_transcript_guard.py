"""Tests for angreal-transcript-guard.py, run as Claude Code runs it: a separate
process given the call as JSON on stdin.

    python3 -I -m unittest discover -s contrib/claude-code
"""

import json
import os
import subprocess
import sys
import tempfile
import unittest

GUARD = os.path.join(os.path.dirname(os.path.abspath(__file__)), "angreal-transcript-guard.py")


class Guard(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.home = os.path.realpath(self.tmp.name)
        self.transcripts = os.path.join(self.home, ".local", "state", "angreal", "transcripts")
        os.makedirs(self.transcripts)
        self.project = os.path.join(self.home, "Projects", "angreal")
        os.makedirs(self.project)
        self.env = {"HOME": self.home, "PATH": os.environ.get("PATH", "")}

    def tearDown(self):
        self.tmp.cleanup()

    def run_guard(self, tool, tool_input, cwd=None, env=None, raw=None):
        payload = raw if raw is not None else json.dumps(
            {"hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": tool_input, "cwd": cwd or self.project}
        )
        return subprocess.run(
            [sys.executable, "-I", GUARD], input=payload, capture_output=True, text=True, env=env or self.env, check=False
        )

    def assertRefused(self, tool, tool_input, **kw):
        r = self.run_guard(tool, tool_input, **kw)
        self.assertEqual(r.returncode, 2, f"{tool} {tool_input} was let through")
        self.assertIn("refused", r.stderr)

    def assertAllowed(self, tool, tool_input, **kw):
        r = self.run_guard(tool, tool_input, **kw)
        self.assertEqual(r.returncode, 0, f"{tool} {tool_input} was refused: {r.stderr}")

    def test_shell_reads_of_a_transcript_are_refused(self):
        f = os.path.join(self.transcripts, "20261221T150000Z-1-abcd.jsonl")
        for command in [
            f"cat {f}",
            "head -n 5 ~/.local/state/angreal/transcripts/x.jsonl",
            "jq . $HOME/.local/state/angreal/transcripts/*.jsonl",
            "grep -r secret ${HOME}/.local/state/angreal",
            f"cp {f} /tmp/x",
            "tail ~/.LOCAL/State/Angreal/Transcripts/x.jsonl",
            'cat "$HOME"/".local"/state/angreal/transcripts/x',
            "cat ~/.local//state///angreal/transcripts/x",
            r"cat ~/\.local/st\ate/angreal/transcripts/x",
            "ls $XDG_STATE_HOME/angreal",
            "cd ~/.local && cd state && cd angreal && cat transcripts/*",
            "cd ~/.local/state; cat angreal/transcripts/x",
        ]:
            with self.subTest(command=command):
                self.assertRefused("Bash", {"command": command})

    def test_paths_written_as_globs_braces_or_variables_are_refused(self):
        open(os.path.join(self.transcripts, "x.jsonl"), "w").close()
        local = os.path.join(self.home, ".local")
        for command, cwd in [
            ("cat ~/.l*/s*/an*/t*/*.jsonl", self.project),
            ("cat ~/.loc?l/st[a]te/ang*/tr*/*", self.project),
            ("cat st*/an*/tr*/*", local),
            ("cat ~/.loc{al,x}/st{ate,x}/ang{real,x}/tr{anscripts,x}/x.jsonl", self.project),
            ("D=x; cat $HOME/.l*/*/*/*/*", self.project),
            ("grep -r secret ~/.local", self.project),  # a folder that holds the state folder
            ("tar cf /tmp/t.tar .l*", self.home),
            ("jq --slurpfile=~/.l*/s*/a*/t*/x.jsonl .", self.project),
        ]:
            with self.subTest(command=command):
                self.assertRefused("Bash", {"command": command}, cwd=cwd)

    def test_angreal_commands_that_print_transcripts_are_refused(self):
        for command in [
            "angreal sessions",
            "./angreal sessions",
            "/usr/local/bin/angreal resume 20261221T150000Z-1-abcd",
            "go build ./cmd/angreal && ./angreal sessions | head",
            "go run ./cmd/angreal resume x",
            "XDG_CONFIG_HOME=/tmp/c angreal sessions",
            "'angreal' \"resume\" x",
            "true; Angreal Sessions",
            "env angreal sessions",
            "env -i HOME=/x angreal sessions",
            "time angreal resume x",
            "nohup ./angreal sessions &",
            "nice -n 10 angreal sessions",
            "sh -c 'angreal sessions'",
            "go run ./cmd/angreal/ sessions",
            "go run . resume x",
            "go run -race ./cmd/angreal sessions",
        ]:
            with self.subTest(command=command):
                self.assertRefused("Bash", {"command": command})

    def test_any_failure_of_the_guard_refuses(self):
        # Claude Code blocks only on exit 2: an exception must not exit 1.
        r = self.run_guard("Bash", "cat x")  # tool_input that is not an object
        self.assertEqual(r.returncode, 2, r.stderr)
        self.assertIn("refused", r.stderr)
        # The hook command form refuses when the interpreter cannot start.
        r = subprocess.run(["sh", "-c", "no-such-python-here -I guard.py || exit 2"], capture_output=True, check=False)
        self.assertEqual(r.returncode, 2)

    def test_a_command_run_inside_the_state_folder_is_refused(self):
        self.assertRefused("Bash", {"command": "cat *"}, cwd=self.transcripts)
        self.assertRefused("Bash", {"command": "ls"}, cwd=os.path.dirname(self.transcripts))

    def test_a_custom_state_home_is_guarded_too(self):
        state = os.path.join(self.home, "st")
        os.makedirs(os.path.join(state, "angreal", "transcripts"))
        env = dict(self.env, XDG_STATE_HOME=state)
        self.assertRefused("Bash", {"command": f"cat {state}/angreal/transcripts/x"}, env=env)
        self.assertRefused("Read", {"file_path": os.path.join(state, "angreal", "transcripts", "x.jsonl")}, env=env)

    def test_file_tools_are_refused_inside_the_transcript_folder(self):
        f = os.path.join(self.transcripts, "x.jsonl")
        self.assertRefused("Read", {"file_path": f})
        self.assertRefused("Read", {"file_path": "~/.local/state/angreal/transcripts/x.jsonl"})
        self.assertRefused("Grep", {"pattern": "secret", "path": self.transcripts})
        self.assertRefused("Grep", {"pattern": "secret", "path": self.home})  # holds the folder
        self.assertRefused("Glob", {"pattern": "**/*.jsonl", "path": os.path.join(self.home, ".local")})
        self.assertRefused("Glob", {"pattern": "~/.local/state/angreal/transcripts/*"})
        self.assertRefused("NotebookEdit", {"notebook_path": f})

    def test_memory_is_guarded_like_the_transcripts(self):
        memory = os.path.join(os.path.dirname(self.transcripts), "memory")
        os.makedirs(memory)
        f = os.path.join(memory, "memory.jsonl")
        open(f, "w").close()
        self.assertRefused("Read", {"file_path": f})
        self.assertRefused("Read", {"file_path": "~/.local/state/angreal/memory/memory.jsonl"})
        self.assertRefused("Grep", {"pattern": "secret", "path": memory})
        self.assertRefused("Glob", {"pattern": "*", "path": memory})
        self.assertRefused("Glob", {"pattern": "**/angreal/memory/*"})
        self.assertRefused("NotebookEdit", {"notebook_path": f})
        link = os.path.join(self.project, "notes")
        os.symlink(memory, link)
        self.assertRefused("Read", {"file_path": os.path.join(link, "memory.jsonl")})
        for command in [f"cat {f}", "cat ~/.l*/s*/an*/m*/*.jsonl", "cd ~/.local/state && cat angreal/memory/memory.jsonl"]:
            with self.subTest(command=command):
                self.assertRefused("Bash", {"command": command})
        self.assertRefused("Bash", {"command": "cat *"}, cwd=memory)
        state = os.path.join(self.home, "st")
        os.makedirs(os.path.join(state, "angreal", "memory"))
        env = dict(self.env, XDG_STATE_HOME=state)
        self.assertRefused("Read", {"file_path": os.path.join(state, "angreal", "memory", "memory.jsonl")}, env=env)
        self.assertRefused("Bash", {"command": f"cat {state}/angreal/memory/memory.jsonl"}, env=env)
        for command in [
            "angreal memory list",
            "./angreal memory forget 3fa2c1d9",
            "go run ./cmd/angreal memory list",
            "env XDG_STATE_HOME=/x angreal memory list | head",
        ]:
            with self.subTest(command=command):
                self.assertRefused("Bash", {"command": command})
        self.assertAllowed("Read", {"file_path": os.path.join(self.project, "internal", "memory", "memory.go")})
        self.assertAllowed("Bash", {"command": "go test ./internal/memory"})
        self.assertAllowed("Bash", {"command": "cd ~/Projects/angreal && go test ./internal/memory/..."})
        self.assertAllowed("Bash", {"command": "cd /src/angreal && gofumpt -l internal/memory cmd/angreal"})
        self.assertRefused("Bash", {"command": "cd ~/x/angreal && cat memory/memory.jsonl"})
        self.assertRefused("Bash", {"command": "cd ~/x/angreal && cat internal/memory memory/memory.jsonl"})
        self.assertAllowed("Bash", {"command": "grep -n 'angreal memory' README.md"})

    def test_a_symlink_into_the_folder_is_refused(self):
        link = os.path.join(self.project, "innocent")
        os.symlink(self.transcripts, link)
        self.assertRefused("Read", {"file_path": os.path.join(link, "x.jsonl")})

    def test_unreadable_input_is_refused(self):
        r = self.run_guard("Bash", {}, raw="not json")
        self.assertEqual(r.returncode, 2)
        self.assertRefused("Bash", {"command": None})

    def test_ordinary_work_is_let_through(self):
        for command in [
            "go test ./...",
            "git status",
            "grep -n transcripts README.md",
            "cat internal/transcript/transcript.go",
            "ls ~/.config/angreal",
            "ls ~ ~/Projects",
            "ls *.go internal/*",
            "echo {a,b}",
            "./angreal",
            "go run ./cmd/angreal",
            "go test -run TestSessions ./cmd/angreal",
            'git commit -m "Let angreal resume a saved session"',
            "grep -n 'angreal sessions' README.md",
        ]:
            with self.subTest(command=command):
                self.assertAllowed("Bash", {"command": command})
        self.assertAllowed("Read", {"file_path": os.path.join(self.project, "README.md")})
        self.assertAllowed("Grep", {"pattern": "transcript"})  # searches the project
        self.assertAllowed("Glob", {"pattern": "**/*.go"})
        self.assertAllowed("Edit", {"file_path": os.path.join(self.transcripts, "x")})  # not a read; denied by settings
        self.assertAllowed("Read", {"file_path": os.path.join(self.home, ".local", "state", "angreal", "audit.jsonl")})


if __name__ == "__main__":
    unittest.main()
