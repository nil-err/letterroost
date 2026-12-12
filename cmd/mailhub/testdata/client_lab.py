"""Offline process regression. Invoked only by TestClientLabProcess."""
import base64
from contextlib import contextmanager
import hashlib
import hmac
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import select
import shutil
import ssl
import subprocess as sp
import sys
import time
from urllib.parse import parse_qs, urlencode

if not __debug__:
    raise RuntimeError("assertions required")

os.umask(0o077)
binary, root = sys.argv[1], Path(sys.argv[2])
live, backup, restored = (root / name for name in ("live", "backup", "restored"))
reset = Path(__file__).resolve().parents[3] / "internal/clientapi/reset-after-restore.sql"
password = secrets.token_urlsafe(32)
secret = secrets.token_bytes(20)
env = dict(PATH=os.environ["PATH"], HOME=str(root), TMPDIR=str(root))


def run(*args, data=b"", variables=env):
    return sp.run(args, input=data, env=variables, stdout=sp.PIPE, stderr=sp.DEVNULL,
                  timeout=15, check=True).stdout.strip()


server_env = dict(env, MAILHUB_MASTER_KEY=os.environ["MAILHUB_MASTER_KEY"],
                  MAILHUB_ADMIN_PASSWORD_HASH=run(binary, "hash-password",
                                                data=password.encode()).decode(),
                  MAILHUB_ADMIN_TOTP_SECRET=base64.b32encode(secret).decode())
cert, key = live / "client-lab.crt", live / "client-lab.key"
run("openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256",
    "-nodes", "-days", "1", "-subj", "/CN=loopback", "-addext", "subjectAltName=IP:127.0.0.1",
    "-keyout", key, "-out", cert)
tls = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
tls.load_verify_locations(cafile=str(cert))
port = 0


@contextmanager
def serve(directory):
    global port, origin, cookie
    cookie = ""
    args = [binary, "serve", "--client-lab", "--listen", f"127.0.0.1:{port}",
            "--data-dir", directory]
    with sp.Popen(args, env=server_env, stdout=sp.PIPE, stderr=sp.DEVNULL) as proc:
        try:
            assert select.select([proc.stdout], [], [], 10)[0]
            match = re.fullmatch(rb"LetterRoost serving on https://127\.0\.0\.1:(\d+)\n",
                                 proc.stdout.readline())
            assert match and port in (0, int(match[1]))
            port = int(match[1])
            origin = f"https://127.0.0.1:{port}"
            assert request("/health")["status"] == "ok"
            run(binary, "healthcheck", "--url", origin + "/health",
                variables=dict(env, SSL_CERT_FILE=str(cert)))
            yield
        finally:
            proc.terminate()
            try:
                proc.wait(timeout=12)
            except sp.TimeoutExpired:
                proc.kill()
                raise
        assert proc.returncode == 0


def request(path, status=200, *, web=False, pair=None, form=None, obj=None, headers=None):
    global cookie
    # No proxies, automatic cookies, redirects or provider lookups.
    h = {}
    if web:
        h.update(Origin=origin, Cookie=cookie)
    if pair:
        h["Authorization"] = "Bearer " + pair["access_token"]
    body = None
    if form is not None:
        body = urlencode(form, doseq=True)
        h["Content-Type"] = "application/x-www-form-urlencoded"
    if obj is not None:
        body = json.dumps(obj)
        h["Content-Type"] = "application/json"
        if pair:
            h["Idempotency-Key"] = secrets.token_urlsafe(32)
    h.update(headers or {})
    conn = http.client.HTTPSConnection("127.0.0.1", port, context=tls, timeout=5)
    try:
        conn.request("POST" if body is not None else "GET", path, body, h)
        res = conn.getresponse()
        data = res.read()
        assert res.status == status, (path.split("?")[0], res.status, status)
        if status == 302:
            return res.getheader("Location")
        if path == "/api/auth/login" and status == 200:
            line = res.getheader("Set-Cookie")
            assert "Secure" in line and "HttpOnly" in line
            cookie = line.split(";")[0]
        if res.getheader("Content-Type", "").startswith("application/json"):
            return json.loads(data)
        if res.getheader("Content-Type", "").startswith("message/rfc822"):
            return data
        return data.decode()
    finally:
        conn.close()


def login():
    fields = dict(username="admin", password=password)
    request("/api/auth/login", 403, web=True, obj=fields, headers={"Origin": "https://other.invalid"})
    request("/api/auth/login", 401, web=True, obj=dict(fields, password=secrets.token_urlsafe(32)))
    assert request("/api/auth/login", 401, web=True, obj=fields)["totp_required"]
    counter = (int(time.time()) // 30).to_bytes(8, "big")
    mac = hmac.digest(secret, counter, "sha1")
    i = mac[-1] & 15
    fields["totp_code"] = "%06d" % ((int.from_bytes(mac[i:i+4], "big") & 0x7fffffff) % 1000000)
    assert request("/api/auth/login", web=True, obj=fields)["authenticated"]


def grant():
    assert "v1" in request("/.well-known/mailhub")["versions"]
    verifier, state = secrets.token_urlsafe(32), secrets.token_urlsafe(32)
    challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
    callback = origin + "/callback"
    scopes = ["mail.read", "mail.attachments", "mail.draft", "mail.send"]
    path = "/oauth/authorize?" + urlencode(dict(response_type="code", client_id="lab",
        redirect_uri=callback, scope=" ".join(scopes), state=state,
        code_challenge_method="S256", code_challenge=challenge))
    request(path, 401)
    page = request(path, web=True)
    assert "lab@example.invalid" in page and challenge[:10] in page and callback in page
    pending = re.search(r'name="id" value="([^"]+)"', page)[1]
    fields = dict(id=pending, decision="allow", account_id="lab", scope=scopes)
    request("/client-web/decision", 403, web=True, form=fields, headers={"Origin": ""})
    location = request("/client-web/decision", 302, web=True, form=fields)
    target, _, query = location.partition("?")
    params = parse_qs(query, keep_blank_values=True, strict_parsing=True)
    assert target == callback and "#" not in location and params.keys() == {"state", "code"}
    assert params["state"] == [state]
    code, = params["code"]
    exchange = dict(client_id="lab", grant_type="authorization_code", redirect_uri=callback,
                    code=code, code_verifier=verifier)
    pair = request("/oauth/token", form=exchange)
    assert request("/oauth/token", 400, form=exchange)["error"] == "invalid_grant"
    assert pair["token_type"] == "Bearer" and pair["scope"].split() == scopes
    return pair


def refresh(pair, status=200):
    return request("/oauth/token", status, form=dict(client_id="lab", grant_type="refresh_token",
                                                    refresh_token=pair["refresh_token"]))


def rejected(pair):
    request("/api/v1/accounts", 401, pair=pair)
    assert refresh(pair, 400)["error"] == "invalid_grant"


def simulate(pair):
    draft = request("/api/v1/drafts", 201, pair=pair, obj=dict(account_id="lab", identity_id="ilab",
        to=["reader@example.invalid"], cc=[], bcc=[], subject="Increment", text="Synthetic delta"))
    path = "/api/v1/drafts/" + draft["id"] + "/send"
    headers = {"If-Match": f'"{draft["version"]}"'}
    request(path, 403, pair=pair, obj={}, headers=headers)
    fields = dict(device_id=pair["device_id"], draft_id=draft["id"])
    page = request("/client-web/send?" + urlencode(fields), web=True)
    assert all(v in page for v in ("Synthetic delta", "reader@example.invalid", pair["device_id"],
                                   f'版本 {draft["version"]} / Confirm'))
    proof = re.search(r'name="proof" value="([^"]+)"', page)[1]
    assert request("/client-web/send", web=True, form=dict(fields, proof=proof, decision="allow"))["confirmed"]
    op = request(path, 202, pair=pair, obj={}, headers=headers)
    return "/api/v1/sends/" + op["id"]


def hashes(folder):
    return {p.relative_to(folder): (p.stat().st_size, hashlib.sha256(p.read_bytes()).digest())
            for p in folder.rglob("*") if p.is_file()}


def copy_files(src, dest):
    names = ("archive", "collections", "drafts")
    run("cp", "-a", *(src / name for name in names), dest)
    for name in names:
        assert hashes(src / name) == hashes(dest / name)


# No certificate in this directory. Address rejection must precede any
# attempt to open data or bind a listener.
bad = sp.run([binary, "serve", "--client-lab", "--listen", "0.0.0.0:0",
              "--data-dir", root / "absent"], env=server_env, capture_output=True, timeout=5)
assert bad.returncode == 1 and b"literal loopback" in bad.stderr and not (root / "absent").exists()

snapshot = "/api/v1/messages?account_id=lab"
with serve(live):
    for path in ("/mcp", "/api/accounts", "/mock-session", "/api/compose/send"):
        request(path, 404)
    login()
    request("/api/v1/accounts", 401, web=True)
    old = grant()
    page = request(snapshot, pair=old)
    assert [item["subject"] for item in page["items"]] == ["Snapshot"]
    feed = "/api/v1/changes?cursor=" + page["sync_cursor"]
    raw_path = "/api/v1/messages/" + page["items"][0]["id"] + "/raw"
    original = request(raw_path, pair=old)
    assert b"Synthetic body" in original
    sent = simulate(old)

with serve(live):
    request("/api/v1/accounts", pair=old)
    pair = refresh(old)
    assert pair["refresh_token"] != old["refresh_token"] and pair["device_id"] == old["device_id"]
    request("/api/v1/accounts", 401, pair=old)
    delta = request(feed, pair=pair)
    event, = delta["events"]
    assert event["type"] == "message.upsert" and not delta["has_more"]
    assert request("/api/v1/messages/" + event["id"], pair=pair)["subject"] == "Increment"
    next_feed = "/api/v1/changes?cursor=" + delta["next_cursor"]
    assert request(sent, pair=pair)["state"] == "sent"

backup.mkdir()
db = backup / "mailhub.sqlite"
assert b"integrity=ok" in run(binary, "backup-db", "--data-dir", live, "--output", db)
copy_files(live, backup)
with serve(live):
    assert request(next_feed, pair=pair)["events"] == []
    assert request(feed, pair=pair)["events"] == [event]
    login()
    request("/client-web/revoke", web=True, form=dict(device_id=pair["device_id"]))
    rejected(pair)
with serve(live):
    rejected(pair)

(restored / "db").mkdir(parents=True)
copy_files(backup, restored)
copy = restored / "db/mailhub.sqlite"
shutil.copy2(db, copy)
assert db.read_bytes() == copy.read_bytes()
assert b"verified 1 ciphertext" in run(binary, "check-master-key", "--data-dir", restored, variables=server_env)
counts = "SELECT (SELECT count(*) FROM client_grants),(SELECT count(*) FROM client_used_refresh),(SELECT count(*) FROM client_cursors);"
assert run("sqlite3", "-readonly", copy, counts) == b"1|1|2"
assert run("sqlite3", "-bail", copy, data=reset.read_bytes()) == b"0|0|0"
assert run("sqlite3", "-readonly", copy, counts) == b"0|0|0"
for file in (cert, key):
    shutil.copy2(file, restored)
with serve(restored):
    rejected(pair)
    rejected(old)
    login()
    assert request("/client-web/devices", web=True)["items"] == []
    fresh = grant()
    for path in (feed, next_feed):
        assert request(path, 410, pair=fresh)["error"]["code"] == "cursor_expired"
    assert request(sent, pair=fresh)["state"] == "sent"
    assert request(raw_path, pair=fresh) == original
    page = request(snapshot, pair=fresh)
    assert sorted(item["subject"] for item in page["items"]) == ["Increment", "Snapshot"]
    assert request("/api/v1/changes?cursor=" + page["sync_cursor"], pair=fresh)["events"] == []
# Check fail-closed startup on a separate synthetic work copy.
work = root / "work"
(work / "db").mkdir(parents=True)
for file in (cert, key):
    shutil.copy2(file, work)
work_db = work / "db/mailhub.sqlite"
shutil.copy2(db, work_db)
run("sqlite3", "-bail", work_db, data=reset.read_bytes())
run("sqlite3", "-bail", work_db, "UPDATE accounts SET sensitivity='work' WHERE id='lab';")
blocked = sp.run([binary, "serve", "--client-lab", "--listen", "127.0.0.1:0",
                  "--data-dir", work], env=server_env, capture_output=True, timeout=5)
assert blocked.returncode == 1 and b"isolated synthetic mailbox" in blocked.stderr

print("HTTPS login + TOTP, consent, PKCE, simulated delivery, restart delta/replay, revoke, "
      "offline reset 1|1|2 -> 0|0|0, restored 401/invalid_grant/410, fresh snapshot OK")
