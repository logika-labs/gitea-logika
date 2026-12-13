---
term: checks.record
aliases: [dependencies, map, test-selection]
description: A branch run of a recording check runs only the test files its changes reach
---

`record = "pytest"` (or `"vitest"`, with `.nock/core/nock/record.mjs` a setup file when `NOCK_RECORD` is set) maps each test file (`focus`) to the files it read, listed, ran or imported; a branch runs those its changes reach, even outside `paths`. A whole run on main writes the map; CI uploads it as `nock-dependencies…` artifacts, fetched via `checks.map_workflow`. `lockfiles` changed runs it whole; `sources` maps a built program to its sources.
