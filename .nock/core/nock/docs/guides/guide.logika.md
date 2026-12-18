---
term: guide.logika
aliases: []
description: In a Logika project, the round that writes the rules which catch bugs before they happen
---

# nock in Logika

nock grew up inside [Logika](https://logika.host), and in a Logika project it
has one more round: the one that catches bugs before they happen, and says
what is worth measuring.

## Tests pass, and the bug ships anyway

Logika is observability and analytics for coding agents. A project declares a
typed ledger, `logika.json`, of the events its code emits as OpenTelemetry
spans: what each event means and the params it carries. Logika's server
judges the stream of events against the ledger's rules, and when the system
misbehaves, it raises an anomaly into a queue your own coding agent works
through: it wakes up, claims the anomaly, reads the evidence and fixes it.

That works only as well as what the code logs and the rules over it: a
rule compares observed values (a decision's inputs beside its outcome, a
write's state before and after), and a value nobody logged, or no rule
reads, never fires. `logika map` shows where they are missing, and Logika's
own docs say what to log and why (`logika docs principles`). Writing rules
is exactly the kind of work that gets skipped: it isn't a feature, nothing
fails without it, and its value shows only on the day it catches something.
So nock makes it a round.


## The logika round

In a project with a `logika.json` at its root and the `logika` CLI on PATH,
nock has one more round, `logika`, with two subrounds, and `nock init`
installs a skill for each: `/logika-instrument` and `/logika-analytics`.
`/logika-instrument` is how a Logika project is instrumented, the first time
as much as again: it sets the project up where it isn't yet (the components
in `logika.json`, the enhancer where each process starts) before its run.

- **`logika.instrument`** splits the code into areas, a subagent each,
  which instruments its area and writes its rules as Logika's playbook says
  (`logika docs instrument`), until `logika map` leaves each item in it
  logged, marked immaterial with its reason in `config.immaterial`, or left
  open with a one-line reason in its report. After the first run it looks
  only at what changed since the last: the commit that ends a run carries
  the trailer `Logika-Instrument: <run>`, and the next run takes up only the
  map's items in the functions and lines changed since, and the events
  whose declaration or rules changed. The trailer is all it keeps between
  runs. It is due once the map's open items grew by 5 since its last run;
- **`logika.analytics`** declares what you want to measure: which params are identities
  and dimensions, the funnels, milestones and views, so that Logika's analytics
  fill from real captures. It is due once 5 events were added to the ledger.

They are never automatic: they run only when you ask. When one is due, the
session start says so, in its one line; `nock status` always says.

## How a run goes

1. **`nock reflect logika.instrument`**, once the project is set up, in its
   brief (`nock docs logika.instrument`), starts a run and writes its
   material: the repository's `logika map` when it starts, and its open
   items in what this run looks at: everything on the first run, what
   changed since the last on a later one.
2. **The lead lists the ways work enters each component** (each router
   or API, each queue's consumers, the webhooks, the scheduled jobs, the
   commands), read from the code, splits the code into areas so that each
   is in one or named in the report as left out with its reason, and
   dispatches one part per area, in parallel: one agent, one area, since
   per-event care degrades when one agent covers too much at once, and
   parts side by side still each hold only one. Each part reads the code, the
   product's docs and copy and real captures, and changes its area's code
   and its own entries in `logika.json`.
3. **A real run verifies it**: each part, then the lead over the whole,
   runs the tests, or the project's demo, under `logika test`, then the
   noise check, `logika replay` unchanged, before anything is submitted. A
   rule that fires on normal behaviour is fixed or dropped, unless what it
   fires on is a real bug.
4. **A rule that needs state the code doesn't record gets it**: the field
   goes into the code and the ledger, rather than a weaker rule.
5. **It works on its own.** What is in doubt, the lead and its parts decide,
   taking the answer they recommend, and the run's report lists every such
   call, with its alternative, for you to review afterwards.
6. **`nock reflect --submit JSON`**, once per run, requires its report and
   a `logika.json` that parses, records the rules and declarations changed,
   each with what showed it, the ledger's numbers and the map's open items
   before and after, and commits the record and `logika.json`, the commit
   ending in its `Logika-Instrument:` trailer.
   Deploying the ledger (`logika sync`) is left to your word.

The analytics subround goes the same way, with one part for the whole and
the lead alone writing `logika.json`.

## Why it is a round

The same idea as the toolbox round, applied to a different kind of tool. A rule
in a ledger is code, not prose: it fires or it doesn't, and the next run can
see which. A run reads what the code does and what production actually
sends, writes down what must hold, and checks it against real traffic before
anything breaks. When a bug does ship, the rule is already there, and your agent
is woken to fix it.

Each subround keeps its own runs, so none moves another's window.
