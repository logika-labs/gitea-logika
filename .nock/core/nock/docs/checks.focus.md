---
term: checks.focus
aliases: [focus, focus-command, gate-only]
description: A branch run points a check at the changed paths, or leaves a gate-only check to --all
---

On a branch run, `[checks.NAME]`'s `focus = ["tests/**/test_*.py"]` appends its changes to `command` when all fit and still exist. `focus_command = "vitest related --run"` takes them instead, any of them unless `focus` narrows; with `directory`, paths are relative to it. A command must fail, not pass, on a path it cannot read. `gate_only = true` runs only with `--all` or named. With `record`, a map chooses the test files (checks.record).
