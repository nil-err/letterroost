"""Read-only personal sign-in. Both adapters are bound to the chosen HTTPS base."""
from base64 import urlsafe_b64encode
from hashlib import sha256
import re
from secrets import token_urlsafe
from urllib.parse import urlencode

from examples.client import callback_code, require

CLIENT = "letterroost-ios"
CALLBACK = "letterroost-ios://oauth/callback"


def binding(data, scope, previous=None):
    account, = data["items"]
    sender, = account["identities"]
    require("mail.read" in set(scope.split()).intersection(account["scopes"]))
    require(re.fullmatch(r"[a-zA-Z0-9_-]{1,256}", account["id"]) and sender["id"] == "self")
    address = sender["address"]
    require(len(address) <= 254 and len(address.partition("@")[0]) <= 64 and
            re.fullmatch(r"[a-z0-9]+(?:\.[a-z0-9]+)*@gmail\.com", address))
    current = (account["id"], sender["id"], address)
    require(previous is None or current == previous)
    return current


def sign_in(request, browser):
    """Caller owns secure storage and revocation. No mailbox input or Web cookie."""
    info = request("GET", ".well-known/mailhub", 200, {}, None)
    require("v1" in info["versions"] and info["api"] == "api/v1/" and
            info["authorize"] == "oauth/authorize" and info["token"] == "oauth/token" and
            info["revoke"] == "oauth/revoke")
    verifier, state = token_urlsafe(32), token_urlsafe(32)
    challenge = urlsafe_b64encode(sha256(verifier.encode()).digest()).decode().rstrip("=")
    registration = dict(client_id=CLIENT, redirect_uri=CALLBACK)
    query = urlencode(dict(registration, response_type="code", state=state, scope="mail.read",
                           code_challenge_method="S256", code_challenge=challenge))
    code = callback_code(browser(info["authorize"] + "?" + query), state, CALLBACK)
    require(len(code) == 43)
    headers = {"Content-Type": "application/x-www-form-urlencoded"}
    pair = request("POST", info["token"], 200, headers, dict(
        registration, grant_type="authorization_code", code=code, code_verifier=verifier))
    try:
        require(pair["token_type"] == "Bearer" and pair["scope"] == "mail.read")
        data = request("GET", info["api"] + "accounts", 200,
                       {"Authorization": "Bearer " + pair["access_token"]}, None)
        return pair, binding(data, pair["scope"])
    except Exception:
        request("POST", info["revoke"], 200, headers,
                dict(client_id=CLIENT, token=pair["refresh_token"]))
        raise
