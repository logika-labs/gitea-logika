"""Drives a fresh Gitea through one demo scenario over its API, for `logika test "logika-demo/run.sh <scenario>"`.

Every scenario builds the same small instance first: an admin (root), Alice who owns the org Acme, Bob in Acme's
team "devs" with write on two of its three private repositories, and Carol outside it. Then it runs its own steps.
Each request prints its method, path and status; a non-2xx answer is printed as such and never stops the run.
"""

import argparse
import os
import base64
import json
import sys
import urllib.error
import urllib.request

# scenario -> the LOGIKA_PLANT it reinstates ("" for none)
SCENARIOS = {
    "normal": "",
    "org_label_filter": "",
    "org_repo_count": "",
    "label_unarchived": "",
    "webhook_auth_dropped": "",
    "milestone_due_wiped": "milestone_due_wiped",
    "lock_by_org": "lock_by_org",
    "commits_count_since": "commits_count_since",
    "dependency_other_repo": "dependency_other_repo",
    "label_twice": "label_twice",
}


class Api:
    def __init__(self, base: str):
        self.base = base
        self.tokens: dict[str, str] = {}

    def call(self, who: str, method: str, path: str, body=None, basic: str | None = None):
        request = urllib.request.Request(self.base + "/api/v1" + path, method=method)
        request.add_header("Content-Type", "application/json")
        if basic:
            request.add_header("Authorization", "Basic " + base64.b64encode(basic.encode()).decode())
        elif who:
            request.add_header("Authorization", "token " + self.tokens[who])
        data = json.dumps(body).encode() if body is not None else None
        try:
            with urllib.request.urlopen(request, data, timeout=60) as response:
                status, raw, headers = response.status, response.read(), response.headers
        except urllib.error.HTTPError as error:
            status, raw, headers = error.code, error.read(), error.headers
        mark = "" if 200 <= status < 300 else "  <-- not 2xx"
        print(f"{who or '-':5} {method:6} {path} [{status}]{mark}")
        if os.environ.get("LOGIKA_DEMO_BODIES") and method == "GET":
            total = headers.get("X-Total-Count")
            print(f"      X-Total-Count: {total}" if total else "", raw[:300].decode(errors="replace"))
        if mark and raw:
            print("      " + raw[:200].decode(errors="replace"))
        try:
            parsed = json.loads(raw) if raw else None
        except ValueError:
            parsed = None
        return status, parsed, headers


def build(api: Api) -> None:
    status, token, _ = api.call("", "POST", "/users/root/tokens", {"name": "demo", "scopes": ["all"]},
                                basic="root:demo-password-1")
    api.tokens["root"] = token["sha1"]
    for name in ("alice", "bob", "carol"):
        api.call("root", "POST", "/admin/users", {"username": name, "email": f"{name}@example.invalid",
                                                 "password": f"{name}-password-1", "must_change_password": False})
        _, token, _ = api.call("", "POST", f"/users/{name}/tokens", {"name": "demo", "scopes": ["all"]},
                               basic=f"{name}:{name}-password-1")
        api.tokens[name] = token["sha1"]

    api.call("alice", "POST", "/orgs", {"username": "acme", "visibility": "public"})
    for repo in ("api", "web", "secret"):
        api.call("alice", "POST", "/orgs/acme/repos", {"name": repo, "private": True, "auto_init": True})
    _, team, _ = api.call("alice", "POST", "/orgs/acme/teams", {
        "name": "devs", "permission": "write", "includes_all_repositories": False,
        "units_map": {"repo.code": "write", "repo.issues": "write", "repo.pulls": "write", "repo.releases": "write"}})
    for repo in ("api", "web"):
        api.call("alice", "PUT", f"/teams/{team['id']}/repos/acme/{repo}")
    api.call("alice", "PUT", f"/teams/{team['id']}/members/bob")

    api.call("alice", "POST", "/repos/acme/api/labels", {"name": "bug", "color": "#ee0701"})
    api.call("alice", "POST", "/orgs/acme/labels", {"name": "urgent", "color": "#d93f0b"})
    for title in ("Login fails on Safari", "Export drops the last row", "Docs: typo in README"):
        api.call("bob", "POST", "/repos/acme/api/issues", {"title": title, "body": "Seen in production."})
    api.call("bob", "POST", "/repos/acme/api/issues/1/labels", {"labels": ["urgent"]})
    api.call("bob", "POST", "/repos/acme/api/issues/2/labels", {"labels": ["bug"]})

    api.call("alice", "POST", "/user/repos", {"name": "diary", "private": True, "auto_init": True,
                                              "description": "Alice's private notes"})


def browse(api: Api) -> None:
    """What every scenario's users also do, none of it touching a bug."""
    api.call("bob", "GET", "/repos/acme/api/issues?state=open&type=issues")
    api.call("bob", "GET", "/repos/acme/api/issues?labels=bug&type=issues")
    api.call("alice", "GET", "/orgs/acme/repos")
    api.call("bob", "GET", "/repos/acme/api/commits?limit=10")
    api.call("bob", "GET", "/user/starred")
    api.call("bob", "GET", "/repos/search?q=api")
    api.call("bob", "GET", "/repos/acme/api/issues/1/timeline")


def scenario(api: Api, name: str) -> None:
    if name == "org_label_filter":
        # live: an org label named in ?labels= is not one of the repo's labels, so no filter applies
        api.call("bob", "GET", "/repos/acme/api/issues?labels=urgent&type=issues")
    elif name == "label_unarchived":
        # live: an edit that leaves is_archived out unarchives the label
        _, label, _ = api.call("alice", "POST", "/repos/acme/api/labels", {"name": "wontfix", "color": "#ffffff"})
        api.call("alice", "PATCH", f"/repos/acme/api/labels/{label['id']}", {"is_archived": True})
        api.call("alice", "PATCH", f"/repos/acme/api/labels/{label['id']}", {"color": "#cccccc"})
        api.call("alice", "GET", f"/repos/acme/api/labels/{label['id']}")
    elif name == "webhook_auth_dropped":
        # live: an edit that leaves authorization_header out removes the one the hook sends
        _, hook, _ = api.call("alice", "POST", "/repos/acme/api/hooks", {
            "type": "gitea", "active": True, "events": ["push"], "authorization_header": "Bearer ci-deploy-token",
            "config": {"url": "http://127.0.0.1:9/deploy", "content_type": "json"}})
        api.call("alice", "PATCH", f"/repos/acme/api/hooks/{hook['id']}", {"active": False})
        api.call("alice", "GET", f"/repos/acme/api/hooks/{hook['id']}")
    elif name == "org_repo_count":
        # live: Bob sees two of Acme's three private repositories, and the header counts three
        api.call("bob", "GET", "/orgs/acme/repos")
    if name in ("milestone_due_wiped", "normal"):
        _, milestone, _ = api.call("bob", "POST", "/repos/acme/api/milestones",
                                   {"title": "v1.0", "due_on": "2027-03-01T00:00:00Z"})
        api.call("bob", "PATCH", f"/repos/acme/api/milestones/{milestone['id']}", {"description": "First release"})
        api.call("bob", "GET", f"/repos/acme/api/milestones/{milestone['id']}")
    if name in ("lock_by_org", "normal"):
        # locking takes a repository admin: Alice makes Bob one on Acme's "api"
        api.call("alice", "PUT", "/repos/acme/api/collaborators/bob", {"permission": "admin"})
        api.call("bob", "PUT", "/repos/acme/api/issues/3/lock", {"lock_reason": "resolved"})
        api.call("bob", "DELETE", "/repos/acme/api/issues/3/lock")
        api.call("bob", "GET", "/repos/acme/api/issues/3/timeline")
    if name in ("commits_count_since", "normal"):
        for i, when in enumerate(("2025-01-10T10:00:00Z", "2025-06-10T10:00:00Z", "2026-11-10T10:00:00Z")):
            api.call("bob", "POST", f"/repos/acme/api/contents/notes/{i}.md", {
                "content": base64.b64encode(f"note {i}\n".encode()).decode(), "message": f"Add note {i}",
                "dates": {"author": when, "committer": when}})
        api.call("bob", "GET", "/repos/acme/api/commits?since=2026-01-01T00:00:00Z&limit=10")
        api.call("bob", "GET", "/repos/acme/api/commits?until=2025-03-01T00:00:00Z&limit=10")
    if name == "normal":
        # the clean twins of the live edits: each names every field it keeps
        _, label, _ = api.call("alice", "POST", "/repos/acme/api/labels", {"name": "wontfix", "color": "#ffffff"})
        api.call("alice", "PATCH", f"/repos/acme/api/labels/{label['id']}", {"is_archived": True})
        api.call("alice", "PATCH", f"/repos/acme/api/labels/{label['id']}", {"color": "#cccccc", "is_archived": True})
        _, hook, _ = api.call("alice", "POST", "/repos/acme/api/hooks", {
            "type": "gitea", "active": True, "events": ["push"], "authorization_header": "Bearer ci-deploy-token",
            "config": {"url": "http://127.0.0.1:9/deploy", "content_type": "json"}})
        api.call("alice", "PATCH", f"/repos/acme/api/hooks/{hook['id']}",
                 {"active": False, "authorization_header": "Bearer ci-deploy-token"})
    if name in ("label_twice", "normal"):
        # Acme has a "bug" label of its own beside the repository's: naming "bug" adds the repository's one
        api.call("alice", "POST", "/orgs/acme/labels", {"name": "bug", "color": "#b60205"})
        api.call("bob", "POST", "/repos/acme/api/issues/3/labels", {"labels": ["bug"]})
        api.call("bob", "GET", "/repos/acme/api/issues/3/labels")
        api.call("bob", "PATCH", "/repos/acme/api/issues/2", {"state": "closed"})
    if name in ("dependency_other_repo", "normal"):
        # Carol may write to her own public repo, and may not read Acme's private "secret"
        api.call("carol", "POST", "/user/repos", {"name": "tracker", "private": False, "auto_init": True})
        api.call("carol", "POST", "/repos/carol/tracker/issues", {"title": "Blocked upstream"})
        api.call("alice", "POST", "/repos/acme/secret/issues", {"title": "Rotate the signing key before launch"})
        api.call("carol", "POST", "/repos/carol/tracker/issues/1/dependencies",
                 {"owner": "acme", "repo": "secret", "index": 1})
        api.call("carol", "GET", "/repos/carol/tracker/issues/1/dependencies")


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--plant", action="store_true", help="print the scenario's LOGIKA_PLANT and exit")
    parser.add_argument("--base")
    parser.add_argument("scenario")
    args = parser.parse_args()
    if args.scenario not in SCENARIOS:
        print(f"unknown scenario: {args.scenario}; one of {', '.join(SCENARIOS)}", file=sys.stderr)
        return 2
    if args.plant:
        print(SCENARIOS[args.scenario])
        return 0
    api = Api(args.base)
    build(api)
    browse(api)
    scenario(api, args.scenario)
    return 0


if __name__ == "__main__":
    sys.exit(main())
