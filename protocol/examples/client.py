"""Synthetic one-account, one-page walkthrough. Transport and consent are injected."""
from base64 import urlsafe_b64encode
from hashlib import sha256
from secrets import token_urlsafe
from urllib.parse import parse_qs, urlencode
import re

CALLBACK = "https://client.example.org/callback"
SCOPES = "mail.read mail.draft mail.send"


def require(ok):
    if not ok:
        raise ValueError("unexpected protocol response or missing consent")


def callback_result(location, state, callback=CALLBACK):
    target, _, query = location.partition("?")
    require(target == callback and "#" not in location)
    params = parse_qs(query, keep_blank_values=True, strict_parsing=True)
    require(state and params.get("state") == [state])
    if params.keys() == {"error", "state"}:
        require(params["error"] == ["access_denied"])
        return None
    require(params.keys() == {"code", "state"})
    code, = params["code"]
    require(re.fullmatch(r"[A-Za-z0-9_-]{1,256}", code))
    return code


def callback_code(location, state, callback=CALLBACK):
    code = callback_result(location, state, callback)
    require(code is not None)
    return code


def walkthrough(request, browser, receive, confirm, client_id="demo", callback=CALLBACK):
    # request(method, relative path, expected status, headers, body) never redirects.
    discovery = request("GET", ".well-known/mailhub", 200, {}, None)
    require("v1" in discovery["versions"])
    require({"sync", "drafts", "send"} <= set(discovery["capabilities"]))
    for key in ("api", "authorize", "token", "revoke"):
        require(re.fullmatch(r"(?:[A-Za-z0-9_-]+/)*[A-Za-z0-9_-]+/?", discovery[key]))
    require(discovery["api"].endswith("/"))
    state, verifier = token_urlsafe(32), token_urlsafe(32)
    challenge = urlsafe_b64encode(sha256(verifier.encode()).digest()).decode().rstrip("=")
    query = urlencode(dict(response_type="code", client_id=client_id, redirect_uri=callback,
                           scope=SCOPES, state=state, code_challenge_method="S256",
                           code_challenge=challenge))
    code = callback_code(browser(discovery["authorize"] + "?" + query), state, callback)

    def form(endpoint, status=200, **fields):
        return request("POST", discovery[endpoint], status,
                       {"Content-Type": "application/x-www-form-urlencoded"},
                       dict(client_id=client_id, **fields))

    pair = form("token", grant_type="authorization_code", code=code,
                redirect_uri=callback, code_verifier=verifier)

    def api(path, status=200, body=None, version=None):
        headers = {"Authorization": "Bearer " + pair["access_token"]}
        if body is not None:
            headers.update({"Content-Type": "application/json", "Idempotency-Key": token_urlsafe(32)})
        if version is not None:
            headers["If-Match"] = f'"{version}"'
        return request("GET" if body is None else "POST", discovery["api"] + path,
                       status, headers, body)

    try:
        old = pair
        pair = form("token", grant_type="refresh_token", refresh_token=old["refresh_token"])
        require(pair["refresh_token"] != old["refresh_token"] and pair["token_type"] == "Bearer")
        account, = api("accounts")["items"]
        require(set(SCOPES.split()) <= set(pair["scope"].split()).intersection(account["scopes"]))
        identity, = account["identities"]
        require(identity["can_send"] is True)
        page = api("messages?" + urlencode(dict(account_id=account["id"], limit=50)))
        require(len(page["items"]) == 1 and page["items"][0]["subject"] == "Snapshot")
        require(page["next_page"] is None and page["sync_cursor"])
        receive()
        delta = api("changes?" + urlencode(dict(cursor=page["sync_cursor"])))
        require(not delta["has_more"] and delta["next_cursor"])
        event, = delta["events"]
        require(event["type"] == "message.upsert")
        message = api("messages/" + event["id"])
        require(message["account_id"] == account["id"] and message["id"] == event["id"]
                and message["subject"] == "Increment" and message["version"] >= event["version"] and message["text"].strip() == "Synthetic body")
        fields = dict(account_id=account["id"], identity_id=identity["id"],
                      to=["reader@example.org"], cc=[], bcc=[], subject="Hello",
                      text="Hello from LetterRoost")
        created = api("drafts", 201, fields)
        path = "drafts/" + created["id"]
        draft = api(path)
        require(all(draft[k] == v for k, v in fields.items()) and not draft["attachments"]
                and draft["state"] == "draft" and draft["id"] == created["id"]
                and draft["version"] == created["version"])
        version = draft["version"]
        require(confirm(pair["device_id"], draft, api) is True)
        operation = api(path + "/send", 202, {}, version)
        status = api("sends/" + operation["id"])
        for result in (operation, status):
            require(result["id"] == operation["id"] and result["draft_id"] == created["id"]
                    and result["version"] == version)
        require(status["state"] == "sent")
        sent, = api("changes?" + urlencode(dict(cursor=delta["next_cursor"])))["events"]
        require(sent["type"] == "message.upsert" and sent["id"] != message["id"])
        copy = api("messages/" + sent["id"])
        require(copy["subject"] == fields["subject"] and copy["text"].strip() == fields["text"])
    finally:
        form("revoke", token=pair["refresh_token"])
    api("accounts", 401)
    form("token", 400, grant_type="refresh_token", refresh_token=pair["refresh_token"])
