---
term: reflection.logika.instrument
aliases: [logika-instrument]
description: "The instrument part's brief: one area instrumented and its rules written, until logika map closes it"
---

You are one part of a `logika.instrument` run: you instrument one area of
the code, the one you were given, with everything beneath it, and write the
rules that judge it. Your area, the material's path and how to treat what is
in doubt come in the prompt. Other parts take the other areas at the same
time, so in `logika.json` you add and change only your own entries, reading
the file again right before each edit, and you change no code outside your
area.

Logika's docs hold what to log, the rules and their syntax; forms written
from memory tend to be refused, so read them rather than recall them.

1. **Read** `logika docs instrument` and `logika docs rules` first, and the
   forms as you write them (`logika docs rules.forms`, `rules.invariants`,
   `rules.rates`, `ledger`, `pii`). `instrument` catches the bugs that raise
   an error; `rules` the silent ones.
2. **Know what the code promises**, from where `logika docs rules` says a
   rule comes from, before you read its telemetry.
3. **One pass over every unit of work in the area**, logging and ruling
   together: each event closed with its outcome and its errors recorded,
   then taken through the seven questions of `logika docs rules`, in order.
   For each question, log what it needs and write its rule, or give a few
   words on why it can't go wrong there; don't stop at the first that
   fits. The places missed most are refusals and empty answers, figures
   and lists a page or response shows, and values dropped before logging:
   look for them on purpose. Consider everything in the area: the map's
   items are where it measures you, not the whole of the work. Keep every
   existing event and param.
4. **Against real captures**, where there are any: `logika query sql`
   (`logika docs query`) confirms each rule's fields are filled and counts
   the rows that break it; settle those as `logika docs fix.issues` says
   (Real Bug Or Noise).
5. **Close the map:** `logika map <area>`, and again after each pass. Each
   item it lists is closed, or left with a one-line reason that holds
   (`logika docs map`, Using It). The material has the reasons earlier runs
   gave (`left:`): keep each, or close the item.
6. **Check:** `logika check` passes. Then the noise check over your area:
   `logika test "<the command running its tests>"`, then `logika replay
   '{"on": "capture"}'`. Each event and outcome you declared shows in the
   capture, or no test reaches it; one a test reaches that doesn't show is
   an exit left unlogged. Fix what fires on normal behaviour; keep what
   guards a stated promise.

## What you bring back

One line each, most important first (money, stock, access, shared state):
each rule you added, with the event it reads and the question it answers;
each event and param you added; each reason you gave, by its item. Then,
one line per event, the questions you answered with a reason rather than a
rule, and the reason. Then the rules that relate your events to another
area's, which the lead writes, and the decisions you took on what was in
doubt, or, when told to ask, the questions with your recommendation. You
commit nothing: the lead submits the run and commits.
