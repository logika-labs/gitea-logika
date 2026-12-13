# Gitea, instrumented with Logika

This is Gitea v28.4.0, instrumented whole for [Logika](https://logika.host) by coding agents. Logika judges what a
running server logs against the rules in [`logika.json`](logika.json) and raises what breaks one. Nobody picked the
events or wrote the rules by hand: `logika init`, then the agents ran Logika's whole-repository instrumentation flow
(nock's `logika.instrument` round) over the server. It is a demonstration that is never synced with upstream, not a
maintained distribution.

It is not affiliated with or endorsed by Gitea; "Gitea" names the upstream project it is a fork of, under that
project's MIT licence ([LICENSE](LICENSE)).

## How it was instrumented

1. `logika init` wrote `logika.json`, the agent instructions and hooks, and set up nock.
2. The lead agent described the one component (the Go server: `main.go`, `cmd/`, `models/`, `modules/`, `routers/`,
   `services/`, `modelmigration/`), started Logika's Go enhancer in `main` (`modules/logika/logika.go`), and left out
   what never runs on the server (`web_src/`, the frontend bundle; tests; build tooling). Each package's tests start
   the enhancer through `models/unittest.MainTest` when `logika test` runs them.
3. `.nock/nock reflect logika.instrument` gave it the material, `logika map`: 5,174 open items in 1,940 files, 0
   events. It split the server into ten areas and ran one agent per area in parallel: issues and notifications; the
   core models (permissions, repositories, users, organizations, tokens); the repository services (pushes, pull
   requests, releases, transfers); Actions; packages; the REST API; the web UI's repository pages; sign-in, sessions
   and the request context; webhooks, mail, migrations and jobs; the libraries, commands and data migrations.
4. Checking the areas as a whole, the lead found the REST API's part had closed its list, search and edit handlers as
   "plain lists that return what a model query returns". Logika's guidance says a list a response shows is a figure
   to judge; it now says so for filters, totals and edits in as many words. The API went back once, to three new
   agents: its issue handlers, its repository handlers, and the rest.
5. The lead wrote the report, ran the noise check over the demo's traffic below, and submitted the round.

| | |
|---|---|
| Agents | 13: 10 areas (18 to 33 minutes each), then 3 on the REST API (25 to 36 minutes each) |
| Events added | 365, with 1,880 params |
| Rules added | 360 events with a `validate`, 8 invariants, 4 follow-ups, 1 rate, 1 anomaly |
| `logika map` | 5,174 open items before; 4,798 after, mostly functions whose caller's event covers them (the map does not follow calls), each area's reasons in the round's report |
| Noise check | each area's package tests under `logika test`, then the demo's clean run, twice, quiet |

The round's record is [`.nock/shared/rounds/logika.instrument/2026-12-13/`](.nock/shared/rounds/logika.instrument/2026-12-13/),
and the code it changed is in the commits before it.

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

## What Logika caught

With the Logika CLI (`curl -fsSL https://logika.host/install.sh | sh`), Go and Python 3,
`logika test "logika-demo/run.sh <scenario>"` builds Gitea, starts it on a fresh SQLite data directory against
Logika's local capture, and drives one scenario through the REST API: Alice owns the organization Acme and its
three private repositories, Bob is in Acme's team "devs" with write on two of them, Carol is outside it. Every span
is judged against `logika.json`. A reinstated bug's scenario sets `LOGIKA_PLANT` to its name.

| Scenario | Upstream | How | Without Logika | Logika |
|---|---|---|---|---|
| `normal` | none | everything below, each the right way: filters by the repository's own label, a full edit of a label and a webhook, a milestone edit, a lock, commits by date, a label named once, a dependency on an issue Carol may not read (404) | nothing logged | nothing raised (twice) |
| `org_label_filter` | [#40403](https://github.com/go-gitea/gitea/issues/40403), open | **live**: `GET /repos/acme/api/issues?labels=urgent`, an org label. It matches none of the repository's labels, so no filter applies and all three issues come back (200) | 200, no log line | `api_issue_list`: *An issue list shows every issue the filters leave* |
| `org_repo_count` | [#34437](https://github.com/go-gitea/gitea/issues/34437), open | **live**: Bob lists Acme's repositories. He gets the two he can read, and `X-Total-Count: 3` counts the one he cannot (200) | 200, no log line | `api_repo_list_of_owner`: *A repository list shows what its viewer may see of an owner* |
| `label_unarchived` | none found | **live**: an archived label edited with only a new colour. `is_archived` left out reads as false, and the label is unarchived (200) | 200, no log line | `api_label_change`: *A label edit changes only what it names* |
| `webhook_auth_dropped` | none found | **live**: a webhook with an `authorization_header`, edited to inactive. The header left out reads as empty, and the hook stops sending it (200) | 200, no log line | `api_webhook_change`: *A webhook edit changes only what was asked and still fires* |
| `milestone_due_wiped` | fixed in [#39869](https://github.com/go-gitea/gitea/pull/39869) | reinstated (`routers/api/v1/repo/milestone.go`): a milestone edit without `due_on` clears its due date | 200, no log line | `api_milestone_change`: *A milestone edit changes only what it names* |
| `lock_by_org` | fixed in [#40291](https://github.com/go-gitea/gitea/pull/40291) | reinstated (`issue_lock.go`): a lock and an unlock in an org's repository are recorded as the org's, not Bob's | 200, no log line | `api_issue_lock_change`: *A lock is recorded as the doing of who locked* |
| `commits_count_since` | [#35886](https://github.com/go-gitea/gitea/issues/35886), fixed in [#38204](https://github.com/go-gitea/gitea/pull/38204) | reinstated (`modules/git/commit2.go`): `GET …/commits?since=` returns the commits since, and `X-Total-Count` counts all of them | 200, no log line | `api_repo_list`: *A list carries the rows its total and page call for* |
| `dependency_other_repo` | fixed in [#36002](https://github.com/go-gitea/gitea/pull/36002) | reinstated (`issue_dependency.go`): Carol makes her issue depend on one in Acme's private repository, judged by her access to her own: 201, the private issue now blocks hers, and her dependency list counts it | 201, no log line | `api_issue_dependency_change`: *A dependency is judged by the doer's access to both issues* |
| `label_twice` | [#39651](https://github.com/go-gitea/gitea/issues/39651), fixed in [#39873](https://github.com/go-gitea/gitea/pull/39873) | reinstated (`issue_label.go`): Acme and its repository both have a label "bug"; Bob adds "bug" and the issue gets both | 200, no log line | `api_issue_label_change`: *An issue's labels are the ones its writer set* |

Logika caught 9/9 bugs: 4/4 live in this release, 5/5 reinstated. Ordinary logging caught 0/9: every request
answered 2xx, and Gitea's log has no error or warning for any of them. The clean run raised nothing, 2/2.

Two past bugs first chosen were dropped, not reinstated: starred repositories listed after access was revoked
(this release re-checks each repository's permission in the API handler, so the fix's removal shows nothing), and
the issue index not updated on close (the API's issue list reads the database unless a keyword is searched).

## What is not covered

- **The web UI**: its forms are instrumented for sign-in, settings, branches, releases, files, forks and issue
  create, comment and delete, but the demo drives the API only.
- **Git over SSH and HTTP pushes, Actions runners, packages and mail** are instrumented and their rules pass their
  package tests; the demo exercises none of them.
- **Known issues the rules already raise** on Gitea's own behaviour, outside the demo, are listed in the round's
  report: notification lists widening on an unknown status, a comment timeline's total equal to its page, pin limits
  answered as 500, and others.
