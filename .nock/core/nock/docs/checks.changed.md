---
term: checks.changed
aliases: [paths, affected]
description: check runs only the checks the branch's changes affect; --all runs every one
---

`.nock/nock check` runs the checks the paths changed since the main branch (committed or not) can affect. `paths = ["src/**", "!src/web/**"]` in `[checks.NAME]` says which (the last glob that matches wins); none means every change. A change no check names runs them all, unless `checks.unaffected` lists it. checks.focus narrows a run to the changes. `check --all` is the full gate (at merge, in CI); `check NAME…` runs exactly those.
