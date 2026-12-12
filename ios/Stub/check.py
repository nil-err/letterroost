"""python3 -B Stub/check.py [--swift] [--schema path/to/openapi.yaml]"""
import argparse
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import subprocess
from threading import Thread
from server import Service


def check_browser_session():
    # SwiftPM excludes the UIKit app. Check the session setup before running the stub.
    source = (Path(__file__).resolve().parents[1] / "App/Browser.swift").read_text()
    lines = [line.strip() for line in source.splitlines()]
    create = source.index("let browser = ASWebAuthenticationSession(")
    setting = "browser.prefersEphemeralWebBrowserSession = true"
    assert setting in lines and source.count("prefersEphemeralWebBrowserSession") == 1
    assert create < source.index(setting) < source.index("browser.start()")


def exercise(port, validate):
    def call(route, schema=None, *, grant="probe", account="a1", status=200,
             body=None, version=1, key="example-01"):
        headers = {}
        if grant:
            headers["Authorization"] = f"Bearer fixture-{grant}-{account}"
        if body is not None:
            headers.update({"Content-Type": "application/json", "Idempotency-Key": key,
                            "If-Match": f'"{version}"'})
        client = HTTPConnection("127.0.0.1", port, timeout=3)
        path = "/hub/" + ("" if route.startswith(".") else "api/v1/") + route
        client.request("GET" if body is None else "PATCH", path,
                       None if body is None else json.dumps(body), headers)
        response = client.getresponse()
        result = json.loads(response.read())
        client.close()
        assert response.status == status, (route, response.status, status)
        if schema in ("Folder", "Account"):
            for item in result["items"]:
                validate(schema, item)
        else:
            validate(schema if status == 200 else "Error", result)
        return result

    call(".well-known/mailhub", "Discovery", grant=None)
    call("accounts", status=401, grant=None)
    call("accounts", "Account")
    call("folders?account_id=a1", "Folder")
    call("messages?account_id=a2&limit=50", status=403)
    first = call("messages?account_id=a1&limit=50", "Page")
    assert first["sync_cursor"] is None
    last = call("messages?account_id=a1&limit=50&page=" + first["next_page"], "Page")
    assert last["sync_cursor"] == "c1"
    assert call("messages/m1", "Message")["remote_state"] == "removed"
    changes = call("changes?cursor=c1", "Changes")
    assert changes["has_more"]
    call("changes?cursor=c2", status=503, grant="interrupted")
    final = call("changes?cursor=c2", "Changes", grant="interrupted")
    assert not final["has_more"] and final["events"][0] == changes["events"][0]
    call("changes?cursor=c3", grant="expired", status=410)
    call("changes?cursor=c3", "Changes", grant="expired")
    write = "messages/m1/flags"
    call(write, grant="lost", status=503, body={"read": True})
    assert call("messages/m1", "Message", grant="lost")["read"]
    original = call(write, "Summary", body={"read": True})
    assert original == call(write, "Summary", body={"read": True})
    call(write, status=409, body={"starred": True})
    call("messages/new/flags", status=409, body={"read": True})
    call("messages/new/flags", "Summary", body={"read": True}, key="example-new")
    assert call("messages/new", "Message")["read"]
    call(write, status=412, body={"starred": True}, key="example-02")
    updated = call(write, "Summary", body={"starred": True}, key="example-03", version=2)
    assert updated["version"] == 3 and updated["starred"] and updated["read"]
    assert not call("messages/m1", "Message", account="a2")["read"]
    call("accounts", "Account", grant="revoked")
    call("accounts", status=403, grant="revoked")
    call(write, status=403, grant="revoked", body={"read": True})
    for grant in ("readonly", "lostread", "recheck"):
        assert "mail.modify" in call("accounts", "Account", grant=grant)["items"][0]["scopes"]
        call(write, status=403, grant=grant, body={"read": True})
        if grant == "recheck":
            call("accounts", status=503, grant=grant)
        accounts = call("accounts", "Account", grant=grant)["items"]
        if grant == "lostread":
            assert not accounts
        else:
            assert accounts[0]["scopes"] == ["mail.read"]
            assert not call("messages/m1", "Message", grant=grant)["read"]
    for char, status, device in [("w", 400, None), ("x", 503, None), ("y", 200, "other"), ("z", 200, "twice")]:
        client = HTTPConnection("127.0.0.1", port, timeout=3)
        client.request("POST", "/hub/oauth/token",
                       "client_id=test&grant_type=refresh_token&refresh_token=" + char * 43,
                       {"Content-Type": "application/x-www-form-urlencoded"})
        response = client.getresponse()
        result = json.loads(response.read())
        client.close()
        assert response.status == status and result.get("device_id") == device
        if device:
            validate("Token", result)
    print("Loopback HTTP fixture checks passed", flush=True)


if __name__ == "__main__":
    check_browser_session()
    parser = argparse.ArgumentParser()
    parser.add_argument("--swift", action="store_true")
    parser.add_argument("--schema")
    args = parser.parse_args()
    validate = lambda name, data: None
    if args.schema:
        import yaml
        from jsonschema import Draft202012Validator, FormatChecker
        with open(args.schema) as source:
            components = yaml.safe_load(source)["components"]

        def validate(name, data):
            schema = {"components": components, "$ref": "#/components/schemas/" + name}
            Draft202012Validator(schema, format_checker=FormatChecker()).validate(data)

    with Service() as service:
        Thread(target=service.serve_forever, daemon=True).start()
        try:
            exercise(service.server_port, validate)
            service.sessions.clear()
            if args.swift:
                env = dict(os.environ, LETTERROOST_PORT=str(service.server_port),
                           NO_PROXY="127.0.0.1", no_proxy="127.0.0.1")
                subprocess.run(["swift", "test", "--jobs", "2"], check=True, env=env)
        finally:
            service.shutdown()
