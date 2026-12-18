---
term: guide.setup
aliases: []
description: Install nock in a repository, make your tests its gate, keep it upgraded, and every setting
---

# Setting up

## Install

Inside the repository you want it in:

```sh
uvx nock init
```

(Or `pipx run nock init`; from a checkout of nock, `uv run --project
~/path/to/nock nock init`.) It:

- vendors nock into `.nock/core/` and writes the `.nock/nock` shim, and
  `.nock/nock.cmd` for cmd.exe and PowerShell on Windows (a core already
  vendored is kept, since `nock upgrade` is what changes it);
- writes `.nock/config.toml` and an empty `.nock/tools/`;
- finds the coding agents the repository uses: Claude Code always; Codex
  when there is a `.codex/` directory or `codex` on PATH; Cursor when there
  is a `.cursor/` directory or `cursor` or `cursor-agent` on PATH;
  Gemini when there is a `.agents/hooks.json` or `agy` on PATH;
- writes the primer, `.nock/context.md`, and imports it into CLAUDE.md; for
  Codex, Cursor and Gemini, which read AGENTS.md, it writes the primer
  there too, between `<!-- nock -->` markers, and keeps it current;
- wires each agent's hooks (`.claude/settings.json`, `.codex/hooks.json`,
  `.cursor/hooks.json`, and in `.agents/hooks.json` a hook named `nock`),
  keeping any hooks of yours there;
- allows each `.nock/nock` command in Claude Code's permissions, one rule
  per command (more on that [below](#what-nocks-agents-may-do));
- installs the skills, and the subagents a subround's parts run as, in
  `.claude/skills/` and `.claude/agents/` (Cursor reads them there). Each is
  its trigger and one line, "Run `.nock/nock docs TERM` and do what it
  says.", so the text it follows always matches the vendored core;
- prints the agents it found, each file it added or changed and what it
  holds, and the next step.

Codex runs a project's hooks only once you trust them: `/hooks` in Codex.

Commit the result. From then on every session in the repository is recorded
when it ends. nock speaks up unasked only a little (a line at a session's
start when a round is due), and shares a usage report only if you say yes when it asks.

## Your tests as the gate

Make your test suite and linters the gate that tools and reflection rounds must
pass, by adding them as checks:

```toml
# .nock/config.toml
[checks.test]
command = "pytest -q"

[checks.lint]
command = "ruff check"
```

Checks run side by side. Those that must not, because they share a build, a
lock or a cache, share a `chain` and run one after another in the order written:

```toml
[checks.clippy]
command = "cargo clippy -- -D warnings"
chain = "rust"

[checks.cargo-test]
command = "cargo test"
chain = "rust"
```

`nock check` runs the checks the branch's changes can affect, `nock check
rust` a chain, `nock check cargo-test` one check of it, and `--all` every one.
A check's `fix` is the command that fixes what it finds, run first with `--fix`.

## Quiet

`reminders = false` keeps nock silent unless asked: no toolbox or standing at
a session's start, and a primer that only says what nock is. Every session is still recorded, and `nock
status` still answers. Set it in `.nock/local/config.toml` to quiet only your
own machine.

## Upgrading

`.nock/nock upgrade` merges the latest release from PyPI into the vendored
core, keeping any local edits to it (a three-way merge against the release you
have), and re-wires the project with the merged core's primer, hooks and
skills.

nock also upgrades itself. Once a day at most, a session you start asks PyPI
whether a newer nock is out and, when the core came from PyPI, runs that upgrade
with `--only-clean`: a clean merge applies, and the session says so in one line
(the changes are yours to commit); a merge that would conflict with your edits
changes nothing, and the session says the release is out, for you to run
`.nock/nock upgrade` and resolve. `upgrade.auto = false` leaves only the word;
`upgrade.check = false` turns both off.

## Settings

`.nock/config.toml` is committed. `.nock/shared/settings.toml`, committed too,
holds the team's settings that `nock config KEY VALUE` writes (`share`,
`reminders`, `agent`) and overrides it. `.nock/local/config.toml` overrides
both on one machine.

| key | default | is |
|---|---|---|
| `branch` | `main` | the main branch, which `changed` diffs against |
| `reminders` | true | whether nock speaks up unasked; false: silent unless asked |
| `run.deadline`, `run.silence` | 3600, 900 | seconds before a supervised process is stopped |
| `checks.NAME.command`, `fix`, `chain`, `directory`, `deadline`, `silence`, `failure_codes` | — | a command that is a check; the command that fixes what it finds; its chain; where it runs and its bounds; the exit codes that mean the code is wrong (`[1]`) |
| `agent.command`, `agent.model`, `agent.deadline` | `claude`, —, 1800 | the headless agent nock dispatches (the sharer, which vets a fit run's summary); it may not bypass or set permissions |
| `permissions.confirm` | `ask` | `ask`: you approve each call of a `confirm=True` command, even in bypass mode; `allow`: the agent runs it only when your request calls for it |
| `upgrade.check`, `upgrade.auto`, `upgrade.index` | true, true, PyPI's `nock` | whether a session start looks for a newer nock; whether it upgrades by itself when the merge is clean; where releases are looked up |
| `share` | — (unanswered) | your answer on the weekly usage report: unset or false sends nothing |
| `endpoints.reflections`, `endpoints.usage`, `endpoints.reports` | `https://api.nock.dev/…` | where a summary, the usage reports and `nock report` go |
| `environment.python`, `setup`, `path`, `dotenv` | —, —, `[]`, — | what tools run in: the project's interpreter and how to make it, PATH entries, a dotenv file |

## What nock's agents may do

nock never bypasses the agent's permission checks: no code path passes it a
flag that skips them, and nock refuses an `agent.command` that does. A
test holds the package to it.

**In your sessions,** the rules `nock init` writes into
`.claude/settings.json` are all there is, one per command, nothing that runs
arbitrary shell:

- `allow`: `.nock/nock` and each command of the toolbox, nock's and the
  project's, which read, record in `.nock/`, or run the project's own committed
  tools and checks;
- `ask`: every `confirm=True` command: the project's own, and nock's `init`
  (it rewrites these rules), `upgrade` (it fetches and merges code; the clean
  upgrade a session start runs by itself is the exception, which
  `upgrade.auto = false` turns off), `share` and `report` (they send something
  out). The agent asks about these even in bypass mode, unless
  `permissions.confirm = "allow"`;
- no rule for `run`, which runs any command: the agent asks about it as it
  would about the command itself.

Re-running `nock init` replaces nock's own rules and keeps everyone else's.

**The agents nock dispatches** (`claude -p`, no one in the session) run in
`dontAsk`: each seat has the tools and allow rules its brief needs and nothing
else, and anything else is refused, never prompted, so a run can't hang on a
question. The project's agent settings aren't loaded, so its allow rules
never widen a seat; your user-level settings still apply.

| seat | may |
|---|---|
| sharer | read; `git log` |

It cannot edit a file or reach the network. What
the agent refused comes back with the session, in its record or log.

**A subround's parts** are subagents of the agent leading it, narrowed by
the subagent types nock installs: the toolbox part reads, edits and runs
commands, kept to `.nock/` by its brief, and the instrument parts edit their
area of the code and `logika.json`; the fit and analytics parts and the
audits' only read and run commands.
