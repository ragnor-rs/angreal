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

# Claude Code runs the hook with /usr/bin/python3, which on macOS is an older
# Python than the one running these tests; its pattern matching differs (a
# bracket with a backwards range is an error there), so the cases that turn on
# it run under both.
INTERPRETERS = [sys.executable]
if os.path.exists("/usr/bin/python3") and os.path.realpath("/usr/bin/python3") != os.path.realpath(sys.executable):
    INTERPRETERS.append("/usr/bin/python3")


class GuardCase(unittest.TestCase):
    """A home folder with transcripts, and the guard run against it."""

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

    def run_guard(self, tool, tool_input, cwd=None, env=None, raw=None, python=None, timeout=None):
        payload = raw if raw is not None else json.dumps(
            {"hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": tool_input, "cwd": cwd or self.project}
        )
        return subprocess.run(
            [python or sys.executable, "-I", GUARD],
            input=payload,
            capture_output=True,
            text=True,
            env=env or self.env,
            check=False,
            timeout=timeout,
        )

    def assertRefused(self, tool, tool_input, **kw):
        r = self.run_guard(tool, tool_input, **kw)
        self.assertEqual(r.returncode, 2, f"{tool} {tool_input} was let through")
        self.assertIn("refused", r.stderr)

    def assertRefusedForState(self, tool, tool_input, **kw):
        """Refused because the call reaches angreal's state, not because the
        guard itself failed."""
        r = self.run_guard(tool, tool_input, **kw)
        self.assertEqual(r.returncode, 2, f"{tool} {tool_input} was let through")
        self.assertIn("refused", r.stderr)
        self.assertNotIn("the guard failed", r.stderr)

    def assertAllowed(self, tool, tool_input, **kw):
        r = self.run_guard(tool, tool_input, **kw)
        self.assertEqual(r.returncode, 0, f"{tool} {tool_input} was refused: {r.stderr}")


class Guard(GuardCase):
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

    def test_a_bracket_with_a_backwards_range_is_plain_text(self):
        # A shell leaves a bracket that matches nothing as written, so a
        # reference like [ABC-809] (C-8 runs backwards) reaches nothing.
        for python in INTERPRETERS:
            for command in [
                'echo "[ABC-809] fix"',
                'git commit -m "[ABC-809] fix the sign-in page"',
                "gh pr create --title [ABC-809]",
                "ls [z-a]",
                "ls [!z-a]",
                "ls [^z-a]",
                "ls [z-abc]",
                "ls x[z-a-]y",
            ]:
                for cwd in (self.project, self.home):
                    with self.subTest(python=python, command=command, cwd=cwd):
                        self.assertAllowed("Bash", {"command": command}, cwd=cwd, python=python)

    def test_a_backwards_range_bracket_that_reaches_state_is_refused(self):
        open(os.path.join(self.transcripts, "x.jsonl"), "w").close()
        for python in INTERPRETERS:
            for command in [
                "cat ~/.local/state/angreal/transcripts/[ABC-809]",
                "cat ~/.loc[z-aa]l/st*/ang*/tr*/x.jsonl",
                "cat ~/.l*/s*/a*/t*/[z-ax]*.jsonl",
                "cat ~/.l*/s*/a*/t*/[!z-ay]*.jsonl",
                "cat ~/.l*/s*/a*/t*/[^y]*.jsonl",
            ]:
                with self.subTest(python=python, command=command):
                    self.assertRefusedForState("Bash", {"command": command}, python=python)

    def test_a_bracket_the_shell_reads_whole_is_read_whole(self):
        # A character class, a quoted or escaped ], or an = inside a bracket:
        # the shell reads each as one bracket matching the l of .local.
        for python in INTERPRETERS:
            for command in [
                "ls ~/.loca[[:alpha:]]",
                "ls ~/.loca[![:digit:]]",
                "ls ~/.loca[[=l=]]",
                r"ls ~/.loca[l\]x]",
                "ls ~/.loca[l']'x]",
                "ls ~/.loca[l=]",
                "X=~/.loca[l=] true",
                r"ls ~/.loca[\!l]",
            ]:
                with self.subTest(python=python, command=command):
                    self.assertRefusedForState("Bash", {"command": command}, cwd=self.home, python=python)
        for command in [r"ls \*.go", "ls '*'", 'echo "a=[b]"', r"echo \[ABC-809\]"]:
            with self.subTest(command=command):
                self.assertAllowed("Bash", {"command": command}, cwd=self.home)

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

    def test_a_call_that_takes_too_long_to_check_is_refused(self):
        # Claude Code lets a call through when its hook times out. Links back
        # to their own folder make this one glob match ten times as many paths
        # with each part.
        for i in range(10):
            os.symlink(".", os.path.join(self.project, f"l{i}"))
        r = self.run_guard("Bash", {"command": "ls " + "/".join("*" * 8)}, timeout=9)
        self.assertEqual(r.returncode, 2)
        self.assertIn("too long to check", r.stderr)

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


class AuditLog(GuardCase):
    """The audit log, in its default place and where log_file moves it."""

    def setUp(self):
        super().setUp()
        self.log = os.path.join(os.path.dirname(self.transcripts), "audit.jsonl")
        self.touch(self.log)
        self.code = os.path.join(self.project, "internal", "audit", "audit.go")
        self.touch(self.code)

    def touch(self, path):
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w", encoding="utf-8"):
            pass

    def settings(self, text, config=None):
        folder = os.path.join(config or os.path.join(self.home, ".config"), "angreal")
        os.makedirs(folder, exist_ok=True)
        with open(os.path.join(folder, "settings.toml"), "w", encoding="utf-8") as f:
            f.write(text)

    def assertRefusedForLog(self, tool, tool_input, **kw):
        r = self.run_guard(tool, tool_input, **kw)
        self.assertEqual(r.returncode, 2, f"{tool} {tool_input} was let through")
        self.assertNotIn("the guard failed", r.stderr)
        # Every refusal ends by naming the audit log, so read the reason alone.
        self.assertIn("audit log", r.stderr.split(". angreal's transcripts, ")[0])

    def assertOrdinaryWorkAllowed(self, **kw):
        for tool, tool_input in [
            ("Read", {"file_path": self.code}),
            ("Edit", {"file_path": self.code}),
            ("Grep", {"pattern": "audit"}),
            ("Grep", {"pattern": r"audit\.jsonl", "path": self.project}),
            ("Grep", {"pattern": "audit.jsonl", "glob": "*.go"}),
            ("Glob", {"pattern": "internal/audit/*.go"}),
            ("Glob", {"pattern": "**/audit*"}),
            ("Bash", {"command": "go test ./internal/audit"}),
            ("Bash", {"command": "cat internal/audit/audit.go"}),
            ("Bash", {"command": "grep -rn audit ."}),
            ("Bash", {"command": "grep -rn 'audit.jsonl' internal README.md"}),
            ("Bash", {"command": "cd ~/Projects/angreal && grep -rn audit.jsonl internal && go test ./internal/audit"}),
        ]:
            with self.subTest(tool=tool, tool_input=tool_input, **kw):
                self.assertAllowed(tool, tool_input, **kw)

    def test_file_tools_are_refused_on_the_log(self):
        folder = os.path.dirname(self.log)
        link = os.path.join(self.project, "innocent")
        os.symlink(self.log, link)
        for tool, tool_input in [
            ("Read", {"file_path": self.log}),
            ("Read", {"file_path": "~/.local/state/angreal/audit.jsonl"}),
            ("Read", {"file_path": self.log.upper().replace(self.home.upper(), self.home)}),
            ("Read", {"file_path": link}),
            ("Grep", {"pattern": "secret", "path": self.log}),
            ("Grep", {"pattern": "secret", "path": folder}),
            ("Grep", {"pattern": "secret", "path": self.home}),
            ("Glob", {"pattern": "*", "path": self.log}),
            ("Glob", {"pattern": "*.jsonl", "path": folder}),
            ("Glob", {"pattern": "~/.local/state/angreal/*.jsonl"}),
            ("Glob", {"pattern": self.log}),
            ("Glob", {"pattern": "**/angreal/audit.jsonl"}),
        ]:
            with self.subTest(tool=tool, tool_input=tool_input):
                self.assertRefusedForLog(tool, tool_input)

    def test_shell_reads_of_the_log_are_refused(self):
        for program in ("cat", "head -n 5", "tail -f", "jq .", "grep secret", "cp"):
            for path in (
                "~/.local/state/angreal/audit.jsonl",
                "$HOME/.local/state/angreal/audit.jsonl",
                "${HOME}/.local/state/angreal/audit.jsonl",
                self.log,
                f'"{self.log}"',
                "\"$HOME\"/'.local/state'/angreal/audit.jsonl",
            ):
                with self.subTest(program=program, path=path):
                    self.assertRefusedForLog("Bash", {"command": f"{program} {path} /tmp/x"})
        self.assertRefusedForLog("Bash", {"command": "cat ~/.l*/s*/an*/au*"})
        self.assertRefusedForState("Bash", {"command": "cat audit.jsonl"}, cwd=os.path.dirname(self.log))

    def test_the_log_under_a_custom_state_home_is_refused(self):
        state = os.path.join(self.home, "st")
        log = os.path.join(state, "angreal", "audit.jsonl")
        self.touch(log)
        env = dict(self.env, XDG_STATE_HOME=state)
        for tool, tool_input in [
            ("Read", {"file_path": log}),
            ("Grep", {"pattern": "secret", "path": log}),
            ("Grep", {"pattern": "secret", "path": state}),
            ("Glob", {"pattern": os.path.join(state, "angreal", "*.jsonl")}),
            ("Bash", {"command": f"cat {log}"}),
            ("Bash", {"command": f"jq . '{log}'"}),
            ("Bash", {"command": "tail ~/st/angreal/audit.jsonl"}),
            ("Bash", {"command": "head $HOME/st/angreal/audit.jsonl"}),
            ("Bash", {"command": "cat $XDG_STATE_HOME/angreal/audit.jsonl"}),
            ("Read", {"file_path": self.log}),  # the default place stays guarded
        ]:
            with self.subTest(tool=tool, tool_input=tool_input):
                self.assertRefusedForLog(tool, tool_input, env=env)

    def test_a_moved_log_is_refused(self):
        folder = os.path.join(self.home, "my logs")
        log = os.path.join(folder, "calls.jsonl")
        self.touch(log)
        for python in INTERPRETERS:
            for line in [
                f'log_file = "{log}"',
                f"log_file = '{log}'  # moved",
                'log_file = "~/my logs/calls.jsonl"',
                r'log_file = "~/my\u0020logs/\U00000063alls.jsonl"',
                '"log_file"="""\n~/my logs/calls.jsonl"""',
                "  'log_file' = '''~/my logs/calls.jsonl'''",
                'Log_File = "~/my logs/calls.jsonl"',
                'system_prompt = """\nBe brief.\n"""\nlog_file = "~/my logs/calls.jsonl"\n[limits]\nx = 1',
                'log_file = "~/my logs/calls.jsonl"\nthis line is not TOML',
            ]:
                self.settings(line)
                for tool, tool_input in [
                    ("Read", {"file_path": log}),
                    ("Grep", {"pattern": "secret", "path": folder}),
                    ("Bash", {"command": f'cat "{log}"'}),
                    ("Read", {"file_path": self.log}),  # the default place stays guarded
                ]:
                    with self.subTest(python=python, line=line, tool=tool, tool_input=tool_input):
                        self.assertRefusedForLog(tool, tool_input, python=python)

    def test_every_spelling_of_a_moved_log_is_refused(self):
        folder = os.path.join(self.home, "my logs")
        log = os.path.join(folder, "calls.jsonl")
        self.touch(log)
        self.settings('log_file = "~/my logs/calls.jsonl"')
        os.symlink(folder, os.path.join(self.home, "short"))
        for i in range(25):
            os.mkdir(os.path.join(self.home, f"d{i}"))
        for command in [
            "cat ~/'my logs'/calls.jsonl",
            r"cat ~/my\ logs/calls.jsonl",
            'jq . "$HOME/my logs/calls.jsonl"',
            'jq . "${HOME}/my logs/calls.jsonl"',
            "cat ~/my*/calls.jsonl",
            "cat ~/short/calls.jsonl",
            "cat ../../short/c*",
            'cat "../../my logs/calls.jsonl"',
            "cd ~/short && cat calls.jsonl",
            "cd ~/short; cat *",
            'cd "$HOME/my logs" && head calls.jsonl',
            r"pushd ~/my\ logs && tail calls.jsonl",
            "cd ~ && cd -P short && cat calls.jsonl",
            f"python3 -c \"print(open('{log}').read())\"",
            'dd if="../../my logs/calls.jsonl"',
            f"grep -f'{log}' x",
            'bash -c "cd ~/short && cat calls.jsonl"',
            "sh -c 'cat ~/sh*/calls.jsonl'",
            "cd ~ && bash -lc 'cat short/c*'",
            "".join(f"cd ~/d{i}; " for i in range(25)) + "cd ~/short && cat calls.jsonl",
        ]:
            with self.subTest(command=command):
                self.assertRefusedForLog("Bash", {"command": command})
        self.assertRefusedForLog("Bash", {"command": "cat calls.jsonl"}, cwd=folder)
        self.assertRefusedForLog("Glob", {"pattern": folder + "/*"})
        self.assertAllowed("Bash", {"command": "cat calls.jsonl"})  # another file of that name
        self.assertAllowed("Read", {"file_path": os.path.join(folder, "calls.jsonl.txt")})
        self.assertOrdinaryWorkAllowed()

    def test_a_longer_path_holding_the_logs_is_another_file(self):
        self.settings('log_file = "/tmp/audit.log"')
        self.assertRefusedForLog("Bash", {"command": "cat /tmp/audit.log"})
        for command in ["cat build/tmp/audit.log", "cat ./tmp/audit.log", "cat /tmp/audit.log.txt", "cat /tmp/audit.log-old"]:
            with self.subTest(command=command):
                self.assertAllowed("Bash", {"command": command})

    def test_a_relative_log_is_matched_by_its_ending(self):
        # The guard cannot know the folder angreal was started in.
        log = os.path.join(self.home, "work", "logs", "calls.jsonl")
        self.touch(log)
        for python in INTERPRETERS:
            for value in ("logs/calls.jsonl", "./logs/calls.jsonl", "../logs/calls.jsonl"):
                self.settings(f'log_file = "{value}"')
                with self.subTest(python=python, value=value):
                    self.assertRefusedForLog("Read", {"file_path": log}, python=python)
                    self.assertRefusedForLog("Bash", {"command": "cat ~/work/logs/calls.jsonl"}, python=python)
                    self.assertRefusedForLog("Grep", {"pattern": "x", "path": os.path.dirname(os.path.dirname(log))}, python=python)
        self.assertAllowed("Read", {"file_path": os.path.join(self.home, "work", "calls.jsonl")})
        self.assertOrdinaryWorkAllowed()

    def test_settings_under_a_custom_config_home_are_read(self):
        log = os.path.join(self.home, "logs", "calls.jsonl")
        self.touch(log)
        config = os.path.join(self.home, "cfg")
        self.settings('log_file = "~/logs/calls.jsonl"', config=config)
        env = dict(self.env, XDG_CONFIG_HOME=config)
        self.assertRefusedForLog("Read", {"file_path": log}, env=env)
        self.assertRefusedForLog("Bash", {"command": f"cat {log}"}, env=env)
        self.assertAllowed("Read", {"file_path": log})  # not the log these settings name

    def test_settings_that_cannot_be_used_leave_the_default_guarded(self):
        path = os.path.join(self.home, ".config", "angreal", "settings.toml")
        os.makedirs(os.path.dirname(path))

        def check(what):
            for python in INTERPRETERS:
                with self.subTest(settings=what, python=python):
                    self.assertRefusedForLog("Read", {"file_path": self.log}, python=python)
                    self.assertRefusedForLog("Bash", {"command": f"cat {self.log}"}, python=python)
                    self.assertAllowed("Read", {"file_path": self.code}, python=python)
                    self.assertAllowed("Bash", {"command": "go test ./..."}, python=python)

        check("missing")
        os.mkdir(path)
        check("a folder")
        os.rmdir(path)
        os.mkfifo(path)
        check("a FIFO")  # opening one would wait for a writer
        os.remove(path)
        for text in [
            "not TOML at all [",
            '# log_file = "~/Projects/angreal/internal/audit/audit.go"',
            'log_file = ""',
            'log_file = "~someone/audit.jsonl"',
            r'log_file = "~/bad\qescape"',
            r'log_file = "~/nul\u0000"',
            r'log_file = "~/\Uffffffff"',
            'log_file = "~"',
            'log_file = "/"',
            'log_file = "."',
            'log_file = ".."',
            "log_file = 3",
        ]:
            self.settings(text)
            check(text)
        with open(path, "wb") as f:
            f.write(b"\xff\xfe\x00")
        check("not UTF-8")

    def test_work_on_the_audit_code_is_let_through(self):
        self.assertOrdinaryWorkAllowed()

    def test_the_snippet_denies_reads_of_the_default_log(self):
        with open(os.path.join(os.path.dirname(GUARD), "settings-snippet.json"), encoding="utf-8") as f:
            deny = json.load(f)["permissions"]["deny"]
        self.assertIn("Read(~/.local/state/angreal/audit.jsonl)", deny)


if __name__ == "__main__":
    unittest.main()
