"""Independent HTTP check of the fields consumed by LetterRoostCore. No proxy or redirects."""
from datetime import datetime
from http.client import HTTPConnection
import json
import os
import re
from urllib.parse import urlencode
from uuid import uuid4

port = int(os.environ["PILOT_PORT"])
access = os.environ["PILOT_ACCESS"]


def call(path, query=None, *, status=200, method="GET", body=None, auth=True, **headers):
    if auth:
        headers["Authorization"] = "Bearer " + access
    if query:
        path += "?" + urlencode(query)
    conn = HTTPConnection("127.0.0.1", port, timeout=8)
    try:
        conn.request(method, "/hub/" + path, body, headers)
        response = conn.getresponse()
        assert response.status == status, (method, response.status, status)
        return json.loads(response.read())
    finally:
        conn.close()


def valid(value):
    return re.fullmatch("[a-zA-Z0-9_-]{1,256}", value)


def summary(item):
    assert valid(item["id"]) and item["account_id"] == "a"
    assert type(item["version"]) is int and item["version"] > 0
    assert all(type(item[k]) is bool for k in ("read", "starred"))
    assert all(isinstance(item[k], str) for k in ("from", "subject", "archive_state", "remote_state"))
    assert isinstance(item["folder_ids"], list) and all(map(valid, item["folder_ids"]))
    assert datetime.fromisoformat(item["received_at"]).tzinfo


discovery = call(".well-known/mailhub", auth=False)
assert "v1" in discovery["versions"] and "sync" in discovery["capabilities"]
api = discovery["api"]
assert api == "api/v1/"
account, = call(api + "accounts")["items"]
assert account["id"] == "a" and set(account["scopes"]) == {"mail.read", "mail.modify"}
call(api + "messages", {"account_id": "b"}, status=403)
query = {"account_id": "a", "limit": 50}
items = []
for size in (50, 1):
    page = call(api + "messages", query)
    assert len(page["items"]) == size
    items.extend(page["items"])
    if size == 50:
        assert valid(page["next_page"]) and not page["sync_cursor"]
        query["page"] = page["next_page"]
cursor = page["sync_cursor"]
assert valid(cursor) and not page["next_page"]
folders = call(api + "folders", {"account_id": "a"})["items"]
assert {f["id"] for f in folders} == {"inbox", "sent"}
for f in folders:
    assert f["account_id"] == "a" and f["version"] > 0 and f["kind"] == "system" and f["name"]
assert len({m["id"] for m in items}) == 51
for item in items:
    summary(item)
    path = api + "messages/" + item["id"]
    mail = call(path)
    summary(mail)
    assert item.items() <= mail.items()
    assert mail["text"].strip() == "Synthetic body" and mail["to"] == ["a@example.invalid"]
    assert mail["cc"] == [] and mail["attachments"][0]["name"] == "x.bin"
initial = call(api + "changes", {"cursor": cursor})
assert initial["events"] == [] and not initial["has_more"]
cursor = initial["next_cursor"]
assert valid(cursor)
# The fixture advanced its clock by 901 seconds. 401 alone says nothing about revocation.
call(api + "accounts", status=401)
refresh = os.environ["PILOT_REFRESH"]
form = {"Content-Type": "application/x-www-form-urlencoded"}
pair = call("oauth/token", method="POST", auth=False, **form,
            body=urlencode({"grant_type": "refresh_token", "client_id": "test", "refresh_token": refresh}))
assert pair["device_id"] == os.environ["PILOT_DEVICE"] and pair["expires_in"] == 900
assert pair["token_type"] == "Bearer" and pair["refresh_token"] != refresh and pair["access_token"] != access
access, refresh = pair["access_token"], pair["refresh_token"]
assert call(api + "accounts")["items"] == [account]
for flag in ("read", "starred"):
    mail = call(path)
    headers = {"If-Match": '"%d"' % mail["version"], "Idempotency-Key": str(uuid4()),
               "Content-Type": "application/json"}
    body = json.dumps({flag: not mail[flag]})
    result = call(path + "/flags", method="PATCH", body=body, **headers)
    summary(result)
    assert result["id"] == mail["id"] and result["version"] > mail["version"]
    assert result[flag] != mail[flag] and result.items() <= call(path).items()
    assert call(path + "/flags", method="PATCH", body=body, **headers) == result
    headers["Idempotency-Key"] = str(uuid4())
    call(path + "/flags", method="PATCH", body=body, status=412, **headers)
changes = call(api + "changes", {"cursor": cursor})
assert valid(changes["next_cursor"]) and not changes["has_more"]
events = changes["events"]
assert len(events) == len({e["event_id"] for e in events}) == 2
assert all(valid(e["event_id"]) and e["id"] == mail["id"] and e["type"] == "message.upsert" for e in events)
assert events[0]["version"] < events[1]["version"] == result["version"]
call("oauth/revoke", method="POST", body=urlencode({"client_id": "test", "token": refresh}),
     auth=False, **{"Content-Type": "application/x-www-form-urlencoded"})
call(api + "accounts", status=401)
print("Python HTTP passed: account isolation, folders, 50+1 messages, details, expiry/401, rotation, flags, replay, 412, changes, revoke/401")
