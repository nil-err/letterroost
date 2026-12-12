"""Browser fixture for the isolated Go pilot only. No ambient cookies or proxies."""
import contextlib
import base64
import http.client
import json
from pathlib import Path
import re
import ssl
import sys
from urllib.parse import urlencode, parse_qs

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "examples"))
import client
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
with contextlib.redirect_stdout(sys.stderr):
    import check


def validate_response(method, path, status, data):
    # Browser HTML, mock login and the pilot-only Web forms are outside the API.
    route = "/" + path.split("?")[0]
    for template, methods in check.spec["paths"].items():
        pattern = re.sub(r"{[^}]+}", "[^/]+", template)
        if method.lower() in methods and re.fullmatch(pattern, route):
            op = methods[method.lower()]
            schema = op["responses"][str(status)]
            if "$ref" in schema:
                schema = check.spec["components"]["responses"][schema["$ref"].split("/")[-1]]
            if "content" in schema:
                try:
                    check.payload(schema, {"response": data}, "response")
                except check.ValidationError as exc:
                    raise ValueError((template, list(exc.path), exc.validator)) from None
            return
    client.require(route.startswith("/client-web/"))

origin, cert = input().split()
client.require(re.fullmatch(r"https://127\.0\.0\.1:[0-9]+", origin))
callback = origin + "/hub/callback"
context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
context.load_verify_locations(cadata=base64.b64decode(cert))
cookie = {}


def request(method, path, expected, headers, body):
    if body is not None:
        if headers["Content-Type"] == "application/json":
            body = json.dumps(body).encode()
        else:
            body = urlencode(body, doseq=True).encode()
    conn = http.client.HTTPSConnection(origin[8:], context=context, timeout=5)
    try:
        conn.request(method, "/hub/" + path, body, headers)
        res = conn.getresponse()
        data = res.read()
        if res.status != expected:
            raise ValueError((method, path.split("?")[0].split("/")[0], res.status, expected))
        if path == "mock-session" or expected == 303:
            cookie["Cookie"] = res.getheader("Set-Cookie").split(";")[0]
        if expected in (302, 303):
            return res.getheader("Location")
        if res.getheader("Content-Type", "").startswith("application/json"):
            result = json.loads(data)
            validate_response(method, path, expected, result)
            return result
        return data.decode()
    finally:
        conn.close()


def web(path, status, fields=None):
    return request("POST" if fields else "GET", path, status,
                   {**cookie, "Accept": "text/html", "Origin": origin, "Content-Type": "application/x-www-form-urlencoded"}, fields)


def browser(path):
    request("POST", "mock-session", 204, {"Origin": origin}, None)
    pending = re.search(r'name="id" value="([^"]+)"', web(path, 200))[1]
    return web("client-web/decision", 302, dict(id=pending, decision="allow",
               account_id="a", scope=client.SCOPES.split()))


def receive():
    print("receive", flush=True)
    client.require(input() == "ok")


def confirm(device, draft, api):
    # Only the isolated pilot is allowed to exercise the missing-confirmation case.
    api("drafts/" + draft["id"] + "/send", 403, {}, draft["version"])
    fields = dict(device_id=device, draft_id=draft["id"])
    html = web("client-web/send?" + urlencode(fields), 200)
    client.require(all(value in html for value in (device, draft["id"], draft["text"],
                       draft["to"][0], f'版本 {draft["version"]} / Confirm')))
    proof = re.search(r'name="proof" value="([^"]+)"', html)[1]
    result = web("client-web/send", 200, dict(fields, proof=proof, decision="allow"))
    client.require(result["confirmed"] is True)
    return True


def first_login(path):
    page = web(path, 200)
    client.require('name="totp_code"' in page and "@" not in page)
    password, otp = input().split()
    resume = web(path, 303, dict(username="fixture", password=password, totp_code=otp))
    client.require(resume.startswith("authorize?") and
                   parse_qs(resume.partition("?")[2]) == parse_qs(path.partition("?")[2]))
    review = web("oauth/" + resume, 200)
    pending = re.search(r'name="id" value="([^"]+)"', review)[1]
    account, = re.findall(r'name="account_id" value="([^"]+)"', review)
    request("GET", "api/v1/accounts", 401, cookie, None)
    return web("client-web/decision", 302, dict(id=pending, decision="allow",
               account_id=account, scope="mail.read"))


if sys.argv[1:] == ["personal"]:
    from examples.personal import sign_in, CLIENT
    request("GET", "api/v1/accounts", 401, {}, None)
    pair, identity = sign_in(request, first_login)
    client.require(identity[:2] == ("fixture", "self"))
    request("POST", "oauth/revoke", 200, {"Content-Type": "application/x-www-form-urlencoded"},
            dict(client_id=CLIENT, token=pair["refresh_token"]))
    request("GET", "api/v1/accounts", 401, {"Authorization": "Bearer " + pair["access_token"]}, None)
    print("Personal: HTML login + TOTP, 303 resume, 302 consent, PKCE, self, revoke OK", file=sys.stderr)
else:
    client.walkthrough(request, browser, receive, confirm, "test", callback)
