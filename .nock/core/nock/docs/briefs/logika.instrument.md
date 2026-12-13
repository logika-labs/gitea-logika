---
term: logika.instrument
aliases: []
description: "Instrumenting a Logika project: set it up, split the code into areas, an agent each, then report"
---

# The logika.instrument subround

This is how a Logika project is instrumented, the first time or again: you
lead it. The parts instrument the code and write its rules, an area each;
you set the project up, split the code, check their work as a whole, report
and submit. Whatever this session was doing waits. The owner settles only
general directions and genuine ambiguities, and reviews the rest in your
report.

**Set up first**, each step only where it is not done yet:

1. **Ask**, unless the request or `logika.json`'s `config.questions` already
   answers it: "While we instrument it, when something's in doubt, should I
   consult you here, or decide and list the decisions in the report for you
   to review afterwards?" Write the answer into `config.questions`: `"ask"`
   or `"nock"`.
2. **Describe the components.** What runs in production goes in
   `logika.json`'s `components` (`logika docs ledger`).
3. **Set the enhancer up** where each process starts (`logika docs
   instrument.<language>`). `logika check` passes.

Then start the run with `.nock/nock reflect logika.instrument`, or pick up
the one under way: it prints the run's material, its agents with their
briefs, the files to write and the submit.

4. **What is owed first.** The last run's rules that fired on normal
   behaviour (`logika query` shows them): fix them or take them out.
5. **Split.** The material is `logika map` when the run started: its
   directories, their open items and the reasons earlier runs gave. Split
   the code into areas, each a component's directory or a part of a large
   one; after the first run, only the areas with open items or changed
   since. The parts instrument every unit of work in their area, not only
   the listed items: the map is a meter, not the plan.
6. **Dispatch** one `logika-instrument` subagent per area, all in one
   message, in the background. Tell each its area, which it owns with
   everything beneath it; the material's path; that in `logika.json` it
   adds and changes only its own entries, reading the file again right
   before each edit; and, by `logika.json`'s `config.questions`, what to do
   with what is in doubt: `"ask"`, bring the question back with its
   recommendation; otherwise take the answer it recommends and list it as
   a decision in its report. If a part fails, say so in the report rather
   than doing its area yourself.
7. **Ask** the owner the questions the parts brought back, a few at a time,
   each with the rule it settles and the answer you propose; carry on with
   your answer meanwhile.
8. **As a whole.** Write the rules the parts brought back that relate one
   area's events to another's. `logika check` passes. `logika map` again:
   an area that left items open without a reason goes back to its part, or
   to a new one, once. Then the noise check, once, over the whole
   (`logika docs replay`): `logika test "<command>"` over the tests and
   what traffic you can run, then `logika replay '{"on": "capture"}'`.
   Settle what it fires on as `logika docs fix.issues` says (Real Bug Or
   Noise): what fires on normal behaviour is fixed; where the docs or copy
   state the promise it breaks, the rule stands and what it fires on is a
   known issue.
9. **Write `report.md`** for the owner: the rules added, each with the
   event it reads; the events and params added; the items left open, with
   their reasons; the decisions the parts took on what was in doubt; what
   the noise check fired on and what you did; the known issues.
10. **Submit** once, from what the parts reported: a change per rule and
    per event instrumented, and each reason a change of kind `reason`, its
    target the item (`silent <file> <function>`, `verdicts <event>`,
    `unread <event>`) and its `why` the reason. Kinds: validate, path,
    timeout, rule, invariant, error, reason, instrumentation, other;
    `tested`, what showed a change, is optional. It requires the ledger to
    parse and commits `logika.json` and the record. Before it, mark each
    component the parts covered `instrumented`, and commit the code they
    changed, saying what it now logs.
11. **Report** the subround in your final message: what is now covered, what
    was left open and why, the decisions taken on what was in doubt, and
    where `report.md` is. Then what is the owner's to do: merge the branch
    holding the instrumentation into the default branch (name both) unless
    it is already there, since Logika Monitor starts the agents it wakes from
    the default branch, and until then they work without the events and
    rules; and run `logika sync`, after which production is judged by the
    new rules.
