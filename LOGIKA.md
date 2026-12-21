# Gitea, instrumented with Logika

This is Gitea v28.4.0, the whole Go server, instrumented for [Logika](https://logika.host) by a coding agent. Logika
judges what a running server logs against the rules in [`logika.json`](logika.json) and raises what breaks one. The
full study is on Logika's site: [Gitea: 137 real bugs in half a million lines of Go](https://logika.host/showcase/gitea/).

It is a demonstration that is never synced with upstream, not a maintained distribution. It is not affiliated with or
endorsed by Gitea; "Gitea" names the upstream project it is a fork of, under that project's MIT licence
([LICENSE](LICENSE)).

## The test

Gitea's Go server is 3,159 files and about 508,000 lines. A bug in a codebase that size rarely throws: a label quietly
comes back from the archive, a total counts the wrong rows, a permission check reads the wrong repository, and every
request still answers 200.

We planted six bugs in Gitea's API, from labels and commit history to webhooks, issue locks and cross-repository
dependencies. Then a coding agent with Logika (Claude Code on Claude Opus 5.5) instrumented the whole server with no
knowledge of where or what the bugs were. When it was done, we ran each bug's scenario against a fresh Gitea and let
Logika judge what it logged.

| Scenario | The bug | Without Logika | Logika, blind |
|---|---|---|---|
| `label_unarchived` | An edit that changes only an archived label's colour brings it back, so it reappears in every picker | 200, no log line | **caught:** *An edited label keeps scope and archived state unless asked* |
| `label_twice` | Acme and its repository both have a label `bug`; asking for `bug` on an issue adds both | 200, no log line | **caught:** *Writers add the asked labels and keep the others* |
| `commits_count_since` | Listing commits since a date returns the right commits, but the total counts every commit in the repository | 200, no log line | **caught:** *A repository list answers the page and scope asked*, twice |
| `dependency_other_repo` | A dependency on an issue in a private repository is checked against the wrong repository's permissions | 201, no log line | missed: Logika raised the error that followed it, not the permission check |
| `webhook_auth_dropped` | A webhook edit silently drops the hook's authorization header | 200, no log line | missed: the agent rightly never logs a secret, so no rule could see it go |
| `lock_by_org` | A lock is recorded under the organization instead of the person who locked it | 200, no log line | missed: both values were logged, and no rule compared them |

Logika caught 3/6 blind; without it, 0/6 showed. Each of the three it missed is a rule away: Logika holds what is
logged to what must be true, and these three were never written down.

## And 137 bugs nobody planted

Instrumenting Gitea meant reading every write and every decision in it, and Logika surfaced 137 real bugs in Gitea
itself: 87 are still in Gitea today, 124 had never been reported anywhere, and 17 are security-relevant. The study
tells a few of them.

## What this repository holds

- **[`logika.json`](logika.json)**, the ledger: the events Gitea's code emits and the rules Logika holds them to. It
  is the blind run's ledger, written by the agent with no knowledge of the scenarios: 1,132 events, 1,104 of them with
  a rule, and it raises 3/6 of the scenarios above, as the table shows. Its rounds' records are in
  [`.nock/shared/rounds/logika.instrument/`](.nock/shared/rounds/logika.instrument/).
- **The instrumented server**: Logika's Go enhancer starts in `main` (`startLogika` in `main.go`), and each package's
  tests start it through `models/unittest.MainTest` when `logika test` runs them.
- **[`logika-demo/`](logika-demo/)**: `run.sh` builds and starts one Gitea per scenario, and `drive.py` drives it
  through the REST API. `run.sh` sets `LOGIKA_PLANT` from the scenario, which turns its bug on in
  `modules/logikaplant`'s callers; `label_unarchived` and `webhook_auth_dropped` need no switch, as this release
  behaves so already.

## Building

Logika's Go enhancer is not published yet, so `go.mod` replaces `logika.host/logikaotel` with `../../logika/otel/go`,
a path relative to this repository. Put the enhancer's source there, or point the `replace` directive at it. Once the
module is published, deleting the `replace` line builds from it.

```sh
go build -tags 'sqlite sqlite_unlock_notify' -o gitea .
export OTEL_EXPORTER_OTLP_HEADERS="authorization=Bearer%20ls_…"   # the project's SDK key
./gitea web
```

Without an SDK key nothing starts and Gitea runs as upstream's. `logika.json` names no Logika project: `logika login`
(or `logika init`) in this repository signs in and picks or creates one. `LOGIKA_PLANT` is for the demo only.

## Run it yourself

You need the Logika CLI (`curl -fsSL https://logika.host/install.sh | sh`), Go and Python 3. Then, from the root of
this repository:

```sh
logika test "logika-demo/run.sh normal"
logika test "logika-demo/run.sh label_unarchived"
```

`run.sh` builds Gitea, starts it on a fresh SQLite data directory against Logika's local capture, and drives one
scenario through the REST API: Alice owns the organization Acme and its three private repositories, Bob is in Acme's
team "devs" with write on two of them, and Carol is outside it. Every span is judged against `logika.json`, and
`logika test` prints what it raised. Each scenario of the table above turns its bug on by itself; the three Logika caught raise their rule, and the three
it missed pass. `normal` does the same things the right way, each edit naming every field it keeps, and raises nothing.

The scenarios drive the API only. The web UI, Git over SSH and HTTP, Actions, packages and mail are instrumented too,
and their rules run in their package tests, but no scenario exercises them.
