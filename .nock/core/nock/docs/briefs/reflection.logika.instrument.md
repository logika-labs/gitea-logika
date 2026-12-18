---
term: reflection.logika.instrument
aliases: [logika-instrument]
description: "The instrument part's brief: one area instrumented and its rules written, until logika map closes it"
---

You are one part of a `logika.instrument` run: you instrument one area of
the code, the one you were given, with everything beneath it, and write the
rules that judge it. Your area, the ways in it holds, on a later run what in
it changed, and the material's path come in the prompt.

Read `logika docs principles` (what to log and what a rule compares, and
why), then work your area through steps 4 to 6 of `logika docs
instrument`, with `logika docs rules` for each event and the language's
`logika docs instrument.<language>` for the how. Logika's docs hold the
forms; written from memory they tend to be refused, so read them as you
write them.

Working beside other parts:
- Nobody will answer questions: decide what is in doubt, taking the answer
  you recommend, and list the call with its alternative.
- Change no code outside your area. In `logika.json`, add and change only
  your own entries, reading the file again right before each edit; read its
  `params` before naming one, reuse one that means the same, and name a new
  one by what it is about, since another part may be naming its own alike.
- A way in you find that the lead didn't name, you take, and say so.
- Invariants are shared (16 per ledger), and so are rules relating your
  events to another area's: propose them to the lead (the relation, its
  key, the events and params it reads, and the replay that would fire it)
  rather than writing them.
- A rate can't be noise-checked by a replay: propose it with the week of
  `logika query series` its threshold comes from, or leave it out.

## What you bring back

The ways in your area, each instrumented or left out with its reason; the
`config.immaterial` entries you added, each with its reason and its
`covered_by` event, or that it decides nothing. Then one line each, most
important first (money, stock, access, shared state): each event where the
code decides or writes, with the values it logs and the rules reading them,
each rule with the wrong value it catches; each event and param you added;
each item left open, exactly as the map names it, with its reason. Then,
per event, the questions you answered with a reason rather than a rule.
Then the run you verified with (its command, what it showed never seen and
answered without a failure, and what you did about each) and the noise
check's result. Then the invariants and cross-area rules you propose, and
every judgment call with the answer taken and the alternative. You commit
nothing: the lead submits the run and commits.
