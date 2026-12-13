---
term: guide.why
aliases: []
description: Why nock exists: the usual problems of AI engineering, code over prose, and an experiment
---

# Why nock

Working with coding agents brings the usual problems of AI engineering:
agents struggling with specific tasks, making decisions on their own and
over-engineering, producing more than anyone can keep on top of, and so on.

nock answers them with a CLI framework and a reflection round that makes it
easy for agents to periodically reflect on their work and add more
agent-friendly commands for themselves.

## Code, not prose

The usual fix for an agent that keeps stumbling is prose: a skill, a note, one
more rule in CLAUDE.md. Those pile up fast, and they have two problems.
They go stale without anyone noticing: when the code moves on, a paragraph
that no longer fits still reads as true. And they are read differently every
time: an agent can follow one, skip it, or half-apply it, and nobody can tell
which.

A command is different. When it no longer fits the project, it breaks: it
exits non-zero, a check fails, and the failure is recorded. So a toolbox can be
kept honest by measuring it, and that became the rule nock lives by:

> **A check beats a hook beats prose.**
>
> A rule that a check enforces cannot be ignored. A behavior that a hook
> triggers cannot be forgotten. Prose is the last resort.

So nock records every session on your machine, and every so often an agent
reads that record and changes the toolbox: a command for the chore that keeps
costing turns, a fix for the one that misbehaves, the retirement of the one
nobody calls. How that works is in [Agents that build their own
tools](#agents-that-build-their-own-tools), and what makes a command easy for an
agent to use is in [A CLI agents can use](#a-cli-agents-can-use).

## An experiment

nock is the toolbox behind [Logika](https://logika.host), where it handles the
scope of that project and its complexity. Logika's agents keep their own
toolbox, and in a Logika project nock runs a second kind of reflection round,
which writes the rules that catch bugs before they happen ([nock in
Logika](#nock-in-logika)).

nock is also an experiment in the future of programming and AI engineering.
What would open source look like in the age of AI? It's no longer just code
that's worth sharing, but what agents learn while working with it. How can
insights into programming with AI be shared, and a community grown around
them?

nock starts small there. A reflection round ends with a summary of what it
learned, written so that nobody could tell which project it came from, and
asks you whether to send it to nock's makers. When nock lacks something, your
agent offers to tell us, in your words, with `nock report`. Nothing leaves your
machine without your yes ([What nock shares](#what-nock-shares)). Everything
else is in your repository: nock is vendored into it as plain,
dependency-free Python, so your agents can read it, and fix it if they must.

If you want to try it, [Setting up](#setting-up) takes a few minutes.
