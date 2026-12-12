"""Offline checks for the proposed LetterRoost wire contract and synthetic exchanges."""
import base64
import hashlib
import json
from pathlib import Path

from examples.personal import binding
from examples.client import callback_code, callback_result

import yaml
from jsonschema import Draft202012Validator, FormatChecker, ValidationError
from openapi_spec_validator import validate

root = Path(__file__).resolve().parent
spec = yaml.safe_load((root / "openapi.yaml").read_text(encoding="utf-8"))
fixtures = json.loads((root / "examples/exchanges.json").read_text(encoding="utf-8"))
validate(spec)
operations = {op["operationId"]: op for methods in spec["paths"].values() for op in methods.values()}


def require(condition, label):
    if not condition:
        raise ValueError(label)


def check(schema, value):
    Draft202012Validator({"components": spec["components"], **schema},
                         format_checker=FormatChecker()).validate(value)


def payload(container, case, field):
    if "content" in container:
        content, = container["content"].values()
        check(content["schema"], case[field])
    else:
        require(field not in case, field)


def exchange(case):
    name = case["operation"]
    op = operations[name]
    params = op.get("parameters", [])
    for loc, key in [("header", "headers"), ("path", "path"), ("query", "query")]:
        values = case[key]
        allowed = {p["name"]: p for p in params if p["in"] == loc}
        require(values.keys() <= allowed.keys(), name + " unexpected " + key)
        for n, param in allowed.items():
            if param["required"] or n in values:
                check(param["schema"], values[n])
    payload(op.get("requestBody", {}), case, "body")
    response = op["responses"][str(case["status"])]
    if "$ref" in response:
        response = spec["components"]["responses"][response["$ref"].split("/")[-1]]
    for n, header in response.get("headers", {}).items():
        check(header["schema"], case["response_headers"][n])
    payload(response, case, "response")


cases = fixtures["cases"]
for case in cases:
    exchange(case)
success = {}
for case in cases:
    if case["status"] < 400:
        success.setdefault(case["operation"], case)
require(success.keys() == operations.keys(), "missing success example")
check(spec["components"]["schemas"]["Wake"], fixtures["wake"])
for path, methods in spec["paths"].items():
    for verb, op in methods.items():
        if not path.startswith("/api/v1/"):
            continue
        require(op.get("security", spec["security"]) == [{"bearer": []}], path)
        for scope in op["x-required-scopes"]:
            check(spec["components"]["schemas"]["Scope"], scope)
        required = {p["name"] for p in op.get("parameters", []) if p["required"]}
        if verb != "get":
            require("Idempotency-Key" in required, path)
            if "{" in path:
                require("If-Match" in required, path)

auth = success["authorize"]["query"]
require(callback_code(success["authorize"]["response_headers"]["Location"], auth["state"])
        == success["exchange"]["body"]["code"], "callback parsing")
form = success["exchange"]["body"]
digest = hashlib.sha256(form["code_verifier"].encode("ascii")).digest()
require(base64.urlsafe_b64encode(digest).decode().rstrip("=") == auth["code_challenge"], "PKCE")
results = []
for case in cases:
    if case["operation"] == "authorize" and case["status"] == 302:
        query = case["query"]
        require(query["redirect_uri"] == form["redirect_uri"], "callback")
        result = callback_result(case["response_headers"]["Location"], query["state"], query["redirect_uri"])
        results.append(result)
require(results == [form["code"], None], "expected success followed by denial")

base = auth["redirect_uri"]
state = auth["state"]
bad_queries = [
    "code=ok&code=duplicate", "code=ok&error=access_denied", "error=access_denied&code=",
    "code=ok&error=", "error=access_denied&error=access_denied", "code=ok&state=duplicate",
    "code=ok#fragment", "error=access_denied#", "code=", "error=wrong", "code=ok&extra=",
    "error=access_denied&%63ode=ok",
]
bad_callbacks = [f"{base}?state={state}&{query}" for query in bad_queries]
bad_callbacks.extend([f"{base}?state={state}", f"{base}?state=wrong&code=ok",
                      f"{base}/?state={state}&code=ok", f"{base}?code=ok"])
for uri in bad_callbacks:
    try:
        callback_result(uri, state, base)
    except ValueError:
        continue
    raise ValueError("accepted invalid callback")
require(success["messages"]["response"]["sync_cursor"] == success["changes"]["query"]["cursor"], "cursor")
send = success["send"]
lookup = success["lookupSend"]["query"]
require(send["path"]["draft_id"] == lookup["draft_id"] == send["response"]["draft_id"], "draft")
require(send["headers"]["If-Match"] == f'"{lookup["version"]}"'
        and lookup["version"] == send["response"]["version"] == success["upload"]["response"]["version"], "version")
require(send["response"]["id"] == success["lookupSend"]["response"]["id"], "send ID")

ios = "letterroost-ios://oauth/callback"
ios_query = f"?state={state}&code={'A' * 43}"
require(callback_code(ios + ios_query, state, ios) == "A" * 43, "personal callback")
for variant in ("oauth:443/callback", "other/callback", "oauth/callback/", "user@oauth/callback"):
    try:
        callback_code("letterroost-ios://" + variant + ios_query, state, ios)
    except ValueError:
        continue
    raise ValueError("accepted inexact personal callback")

invalid = [
    dict(success["authorize"], query={**auth, "redirect_uri": ios}),
    dict(success["exchange"], body={**form, "redirect_uri": ios}),
    dict(send, headers={"If-Match": '"3"'}),
    dict(send, headers={**send["headers"], "If-Match": "3"}),
    dict(send, response={**send["response"], "state": "delivered"}),
    dict(success["flags"], body={}),
    dict(success["exchange"], body={k: v for k, v in form.items() if k != "code_verifier"}),
    dict(success["authorize"], query={**auth, "code_challenge_method": "plain"}),
    dict(success["createDraft"], body={**success["createDraft"]["body"], "mode": "reply"}),
    dict(success["changes"], response={"events": [], "has_more": True}),
]
for case in invalid:
    try:
        exchange(case)
    except (ValidationError, KeyError):
        continue
    raise ValueError("accepted invalid " + case["operation"])
print(f"OpenAPI {spec['openapi']} OK: {len(operations)} operations, {len(cases)} exchanges, "
      f"1 wake, {len(invalid)} invalid exchanges and {len(bad_callbacks)} invalid callbacks rejected, 4 personal variants rejected")

# Build a synthetic, syntax-only address for the personal service profile.
sender = dict(id="self", address="z" * 64 + "@gmail.com", can_send=False)
account = dict(id="a", identities=[sender], scopes=["mail.read"])
prior = binding({"items": [account]}, "mail.read")
require(prior == ("a", "self", sender["address"]), "personal binding")
bad_accounts = [
    [], [account, account], [dict(account, identities=[])],
    [dict(account, identities=[sender, sender])],
    [dict(account, identities=[dict(sender, id="alias")])],
    [dict(account, identities=[dict(sender, address="invalid")])],
    [dict(account, identities=[dict(sender, address="y" * 64 + "@gmail.com")])],
    [dict(account, id="other")], [dict(account, scopes=[])],
]
for items in bad_accounts:
    try:
        binding({"items": items}, "mail.read", prior)
    except ValueError:
        continue
    raise ValueError("accepted invalid personal binding")
print(f"Personal binding OK, {len(bad_accounts)} invalid account results rejected")
