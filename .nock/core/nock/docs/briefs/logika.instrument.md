---
term: logika.instrument
aliases: []
description: "Instrumenting a Logika project: set it up, split the code into areas, an agent each, then report"
---

# The logika.instrument subround

You lead this run: the parts instrument the code and write its rules, an
area each; you set the project up, split the code, hold their work to the
whole, report and submit. Whatever this session was doing waits. How to
instrument is Logika's playbook, `logika docs instrument`, and what to log
and why is `logika docs principles`: read both first. This brief adds only
how a nock run goes.

The run works on its own: what is in doubt, you and the parts decide,
taking the answer you recommend, and your report lists every such call
with its alternative for the owner to review.

1. **Set up**, where not done yet: the playbook's step 1 (components,
   enhancer, build commit). `logika check` passes.
2. **Start the run** with `.nock/nock reflect logika.instrument`, or pick
   up the one under way: it prints the material (`logika map` when the run
   started, and what this run looks at), the agents and the submit. A first
   run looks at the whole repository; a later one only at what changed
   since the latest commit carrying a `Logika-Instrument:` trailer.
3. **What is owed first:** the last run's rules that fired on normal
   behaviour (`logika query` shows them): fix them or take them out.
4. **List the ways in and split** into areas, as the playbook's step 2
   says; on a later run only the areas holding what changed.
5. **Dispatch** one `logika-instrument` subagent per area, all in one
   message, in the background: one agent, one area, since per-event care
   degrades when one agent covers too much at once, and parts running in
   parallel still each hold only one. Tell each: its area (it owns everything
   beneath it), the ways in it holds from your list, on a later run what
   in it changed, the material's path, and the command running its tests
   (and the project's demo, if any) for its own run. If a part fails, say so
   in the report rather than doing its area yourself.
6. **As a whole**, the playbook's step 7, and: write the invariants the
   parts proposed (`logika docs rules.invariants`: 16 per ledger, so join
   related ones), each fired once by its replay, and the rates they
   proposed, each with the week of `logika query series` it rests on
   (one without it stays out, said in the report); read each
   event the parts added where the code decides or writes, and send back to
   its part, once, any that carries no value the decision read or the write
   changed, or whose rules catch no wrong value they name; read each
   `config.immaterial` entry against `logika docs principles` (Closing What
   Needs Nothing) and take out any that doesn't hold, its items going back.
   Then `logika map`: an area with items open without a reason, or a way in
   left out unsaid, goes back to its part or a new one, once.
7. **Verify over the whole**, as `logika docs test` says (After
   Instrumenting): the project's demo, else its tests, under `logika test`;
   send what it shows to the part whose area holds it, once; then the noise
   check over that capture and over one of the tests. No rule is submitted
   still firing on normal behaviour unless what it fires on is a real bug.
8. **Write `report.md`** for the owner: the map's first line before and
   after; the ways in, each with its part or, left out, its reason and what
   it would take; each `config.immaterial` entry with its reason; per area,
   the values its events log where the code decides or writes and the rules
   reading them; what is left open, each with its reason; the events and
   params added; every judgment call with the answer taken and the
   alternative; the run you verified with and what it showed; the noise
   check (its command, rules judged, each that fired and what became of
   it); the real bugs found, as known issues.
9. **Submit** once: mark each component the parts covered `instrumented`
   and commit the code they changed, saying what it now logs; then
   `.nock/nock reflect --submit` with a change per rule and per event
   instrumented, each with its `kind` (validate, path, timeout, rule,
   invariant, error, instrumentation, other), `target`, `why` (what in the
   code or the docs called for it) and `expect` (what it fires on, or what
   now shows), `tested` where something showed it. It requires the ledger to
   parse and commits it with the record, ending in the trailer
   `Logika-Instrument: <run>`.
10. **Report** in your final message: what is now covered, immaterial and
   left open (ways in left out first), the judgment calls, and where
   `report.md` is. Then the owner's to do: review those calls; merge the
   branch holding the instrumentation into the default branch (name both),
   since Logika Monitor starts its agents from there; and run `logika sync`,
   after which production is judged by the new rules.
