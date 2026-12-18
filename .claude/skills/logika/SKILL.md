---
name: logika
description: How to work with Logika in this repository. Use for anything production: an issue, a bug, an error, an anomaly or Logika's queue; a question about usage, performance, conversion, or what happened to a user, an order or a request; adding, changing or reviewing logs, spans, tracing or telemetry; and editing logika.json.
---

This repository declares the events its code emits in `logika.json` and sends them as OpenTelemetry spans; Logika judges production against them and raises what breaks into a queue that coding agents work through. What to do is in the docs built into the CLI: run `logika docs <term>` and do what it says.

- What to log and what a rule compares, and why: `logika docs principles`. Every playbook below starts from it.
- Something wrong in production (an issue, a bug, an anomaly, Logika's queue): `logika docs fix`.
- A question about production (how many, how fast, who, what happened to a user, an order or a request, whether a release changed something): `logika docs investigate`.
- Logging the code you write or change, or a whole repository: `logika docs instrument`, and `logika docs instrument.<language>` (`python`, `typescript`, `rust`, `java`, `go`, `dotnet`, `ruby`, `cpp`, …) for the how. Where nock is set up, its `logika-instrument` skill runs the whole repository.
- Writing rules: `logika docs rules`; what is worth measuring: `logika docs analytics`.
- The tools: `logika docs map` (is it done), `check`, `test` and `replay` (does it behave, is it quiet), `query`; `logika.json` itself: `logika docs ledger`.
- Everything else: `logika docs` lists the terms.
