## nock

This project uses nock to stay coherent across sessions, which matters as
much as getting each task done: you start knowing nothing of earlier
sessions, and nock keeps what they learned and the tools agents built.

- **Read `.nock/shared/memory.md` first:** what nock has learned about this
  project and its owner, in short lines, each pointing to the files that hold
  the detail. Follow the lines that bear on your work. Tell the owner (or
  your orchestrator) what you learn that is worth remembering; reflection
  keeps the file.
- **Report to whoever dispatched you:** the owner in the session, or the
  agent that dispatched you, in your final message: what changed and where
  (paths, commits), what you checked, what needs the owner's word, what is
  left, and anything worth remembering. What only the owner can settle: say
  so, carry on with the most conservative reasonable answer, and don't wait.
- **Run noisy or long commands through `.nock/nock run -- COMMAND`**
  (Claude Code asks about it as about the command itself), and
  `.nock/nock check` before you finish: the checks your changes can affect
  (`check --all` runs them all). Exit codes: 1 fix the code, 42
  fix the machine or the state, 50 and up retry or escalate.
- **Tell nock's makers what nock lacks:** when the user needs something nock
  doesn't do, or something in nock is broken or confusing, tell them and
  offer to send it with `.nock/nock report "…"`. This channel matters to the
  makers: it is how nock learns what to fix. Send only on the user's
  go-ahead (then with `--yes`), never on your own, and never code or secrets
  unless they ask.
