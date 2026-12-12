"""Loopback-only LetterRoost fixtures, with isolated state per synthetic grant."""
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import re
from urllib.parse import parse_qs, urlsplit


def letter(account, name, age=0):
    when = datetime.now(timezone.utc) - timedelta(days=age)
    return dict(id=name, account_id=account, thread_id="thread", version=1,
                subject="取书通知 " + name, received_at=when.strftime("%Y-%m-%dT%H:%M:%SZ"),
                read=False, starred=False, folder_ids=["inbox"], archive_state="stored",
                remote_state="removed", **{"from": "shop@example.org"})


class Service(HTTPServer):
    def __init__(self, port=0):
        # Avoid HTTPServer's hostname lookup.
        self.sessions = {}
        super().__init__(("127.0.0.1", port), Handler)

    def server_bind(self):
        self.socket.bind(self.server_address)
        self.server_address = self.socket.getsockname()
        self.server_name, self.server_port = self.server_address


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, status, body):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def fail(self, status, code):
        self.reply(status, dict(error=dict(code=code, retryable=status >= 500, request_id="fixture")))

    def do_POST(self):
        if self.path != "/hub/oauth/token":
            return self.fail(404, "unknown")
        fields = parse_qs(self.rfile.read(int(self.headers["Content-Length"])).decode())
        if fields.get("client_id") != ["test"] or fields.get("grant_type") != ["refresh_token"]:
            return self.reply(400, {"error": "invalid_request"})
        value = fields.get("refresh_token", [""])[0]
        if value == "x" * 43:
            return self.reply(503, {"error": "temporarily_unavailable"})
        if value in ("y" * 43, "z" * 43):
            return self.reply(200, dict(device_id="other" if value.startswith("y") else "twice",
                                        access_token="b" * 43, refresh_token="c" * 43,
                                        token_type="Bearer", expires_in=900, scope="mail.read mail.modify"))
        return self.reply(400, {"error": "invalid_grant"})

    def do_GET(self):
        url = urlsplit(self.path)
        if url.path == "/hub/.well-known/mailhub" and self.command == "GET":
            if "Authorization" in self.headers:
                return self.fail(400, "unexpected_auth")
            return self.reply(200, dict(versions=["v1"], api="api/v1/", authorize="oauth/authorize",
                                        token="oauth/token", revoke="oauth/revoke", capabilities=["sync"],
                                        max_attachment_bytes=10485760))
        match = re.fullmatch(r"Bearer fixture-([a-z]+)-(a[12])", self.headers.get("Authorization", ""))
        if not match:
            return self.fail(401, "invalid_token")
        grant, account = match.groups()
        state = self.server.sessions.setdefault((grant, account), {})
        if "messages" not in state:
            state["messages"] = {name: letter(account, name, age) for name, age in
                                 [("m1", 0), ("gone", 2), ("old", 45), ("new", 0)]}
        messages = state["messages"]
        if state.get("revoked"):
            return self.fail(403, "revoked")
        if not url.path.startswith("/hub/api/v1/"):
            return self.fail(404, "unknown")
        route = url.path.removeprefix("/hub/api/v1/")
        query = parse_qs(url.query)
        if self.command == "PATCH":
            if route not in ("messages/m1/flags", "messages/old/flags", "messages/new/flags"):
                return self.fail(404, "unknown")
            if grant in ("readonly", "lostread", "recheck"):
                state["write_denied"] = True
                return self.fail(403, "modify_denied")
            return self.patch_flags(state, messages[route.split("/")[1]])
        if route == "accounts":
            if grant == "revoked":
                state["revoked"] = state.get("seen", False)
                state["seen"] = True
                if state["revoked"]:
                    return self.fail(403, "revoked")
            scopes = ["mail.read", "mail.modify"]
            if state.get("write_denied"):
                if grant == "recheck" and not state.get("failed"):
                    state["failed"] = True
                    return self.fail(503, "temporary")
                if grant == "lostread":
                    return self.reply(200, dict(items=[]))
                scopes = ["mail.read"]
            return self.reply(200, dict(items=[dict(id=account, label="Fixture", identities=[],
                                                    scopes=scopes)]))
        if route in ("messages", "folders") and query.get("account_id") != [account]:
            return self.fail(403, "wrong_account")
        if route == "folders":
            return self.reply(200, dict(items=[dict(id="inbox", account_id=account, name="Inbox",
                                                    kind="inbox", parent_id=None, version=1)]))
        if route == "messages":
            if query.get("limit") != ["50"] or set(query) - {"limit", "page", "account_id"}:
                return self.fail(400, "snapshot_required")
            if "page" not in query:
                return self.reply(200, dict(items=[messages["m1"], messages["gone"]],
                                            next_page="p2", sync_cursor=None))
            if query["page"] != ["p2"]:
                return self.fail(400, "bad_page")
            return self.reply(200, dict(items=[messages["old"]], next_page=None, sync_cursor="c1"))
        if route in ("messages/m1", "messages/old", "messages/gone", "messages/new"):
            name = route.split("/")[-1]
            item = messages[name].copy()
            if grant == "foreign":
                item["account_id"] = "a2" if account == "a1" else "a1"
            address = "reader@example.org" if account == "a1" else "team@example.net"
            return self.reply(200, dict(item, to=[address], cc=[], text="灯光与书架 " + account,
                                        html="", attachments=[]))
        if route == "changes":
            cursor = query.get("cursor", [""])[0]
            event = dict(event_id="e1", type="message.remove", id="gone", version=2)
            if cursor == "c1":
                return self.reply(200, dict(events=[event], next_cursor="c2", has_more=True))
            if cursor == "c2":
                if grant == "interrupted" and not state.get("failed"):
                    state["failed"] = True
                    return self.fail(503, "temporary")
                events = [event, dict(event_id="e2", type="message.upsert", id="gone", version=1),
                          dict(event_id="e3", type="message.upsert", id="new", version=1)]
                return self.reply(200, dict(events=events, next_cursor="c3", has_more=False))
            if cursor == "c3" and (grant != "expired" or state.get("expired")):
                return self.reply(200, dict(events=[], next_cursor="c3", has_more=False))
            state["expired"] = True
            return self.fail(410, "cursor_expired")
        self.fail(404, "unknown")

    do_PATCH = do_GET

    def patch_flags(self, state, mail):
        key = self.headers.get("Idempotency-Key")
        version = self.headers.get("If-Match")
        try:
            body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))))
        except ValueError:
            return self.fail(400, "invalid_json")
        if not key or not version or not isinstance(body, dict) or len(body) != 1 or not all(
                k in ("read", "starred") and isinstance(v, bool) for k, v in body.items()):
            return self.fail(400, "invalid_flags")
        recorded = state.setdefault("keys", {})
        if key in recorded:
            if recorded[key][:3] != (mail["id"], version, body):
                return self.fail(409, "key_conflict")
            return self.reply(200, recorded[key][3])
        if "fixture-conflict-" in self.headers["Authorization"] and not state.get("race"):
            state["race"] = True
            mail["version"] += 1
        if version != '"%s"' % mail["version"]:
            return self.fail(412, "version_conflict")
        mail.update(body)
        mail["version"] += 1
        recorded[key] = (mail["id"], version, body, mail.copy())
        if "fixture-lost-" in self.headers["Authorization"] and not state.get("lost"):
            state["lost"] = True
            return self.fail(503, "response_lost")
        self.reply(200, mail)


if __name__ == "__main__":
    with Service(18761) as server:
        server.serve_forever()
