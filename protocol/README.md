# LetterRoost Client Protocol · v1 proposal

[中文接入指南](README.zh-CN.md) · [OpenAPI 3.1](openapi.yaml) · [Synthetic exchanges](examples/exchanges.json)

**Draft 0.2.0.** OpenAPI describes the public proposal, including features a particular installation may lack. No live service or credentials are provided. [License](LICENSE) covers the protocol prose under [CC BY 4.0](LICENSES/CC-BY-4.0.txt) and OpenAPI, examples, test code and project-owned generated code under [MIT](LICENSES/MIT.txt).

## Personal iOS mode

**First sign-in.** Enter only the HTTPS service URL. Preserve its prefix and discover `.well-known/mailhub` without credentials. Start a system browser session (`ASWebAuthenticationSession`) for the discovered authorization endpoint with fresh state and S256 PKCE as below. The user signs in on that service and approves access there. No mailbox address, provider password or QR code is needed in the app.

1. The isolated personal service registers exactly `client_id=letterroost-ios` and `redirect_uri=letterroost-ios://oauth/callback`. Send the identical pair at authorization and code exchange. This exception is limited to that registration. The public draft still requires HTTPS callbacks.
2. Bind one pending attempt to the instance and consume it once. Match the entire callback before the query, including scheme, host and path. Reject userinfo, port, extra slash, fragment, duplicate or extra fields. Require the original state and exactly one of a code or `error=access_denied`. Stop on denial or cancellation. Personal state, verifier and code each encode 32 bytes as 43 unpadded base64url characters.
3. Exchange the code at the same service. With the resulting bearer token, GET `api/v1/accounts` under the instance prefix. Require one account and one identity with ID `self`, valid IDs and address, and `mail.read` in both the token and account scopes. Bind the returned account ID, identity ID and address to this instance and grant. Stop on ambiguity, missing data or changed binding. Never guess from a label or silently switch identities.

**Browser sequence.** For example, enter `https://mail.example.org:8443/hub/`. The [personal example](examples/personal.py) takes two adapters bound to that service and requests only `mail.read`. With no session, the browser gets HTML at `oauth/authorize`, submits the service username, password and TOTP on that page and receives 303 to resume the original request. With an existing session it can go directly to consent. Approval returns 302 to the registered app callback. Keep cookies and login fields inside the browser. Anonymous and cookie-only account requests both return 401. Use the bearer token to bind the identity before reading mail. Recheck the saved account and address on subsequent access. The example checks the personal server's canonical Gmail address format.

**Limits.** Personal mode exposes one verified personal Gmail account, a bounded view of the latest 50 source messages and read access by default. Optional self-send requires drafts and send capabilities, corresponding grants, `can_send` and separate Web approval for each version. Only a new plain message to the same address is allowed, without Cc, Bcc or attachments. The public draft below describes broader capabilities.

| Mode | Client and callback | Use |
| --- | --- | --- |
| Personal | `letterroost-ios`, `letterroost-ios://oauth/callback` | System browser, one verified mailbox |
| `--client-lab` | `lab`, `https://127.0.0.1:8443/callback` for IPv4 loopback | Isolated synthetic account, no upstream delivery |
| Generic test fixture | `test`, temporary HTTPS base plus `callback` | Simulated consent and delivery |

The lab registration cannot receive the personal iOS callback.

## Public draft

### First session

1. Start with a user-confirmed HTTPS instance ending in a slash, such as `https://mail.example.org/hub/`. GET `.well-known/mailhub` there without credentials. Preserve `/hub/` when joining paths, including behind a proxy. Accept only relative endpoints within that prefix. Reject origin changes, downgrade, traversal and redirects on API calls. Stop if `versions` lacks `v1`. Resolve `authorize`, `token`, `revoke` and `api` against the instance. The example API base becomes `https://mail.example.org/hub/api/v1/`.
2. The administrator registers a public client name and exact HTTPS callback (no fragment, wildcard or query) in Web. Use the issued `client_id` without a client secret. Generate fresh random state and a PKCE verifier (32 random bytes each, unpadded base64url). Set `code_challenge` to unpadded base64url of SHA-256 of the ASCII verifier. Open GET `oauth/authorize` in the system browser with URL-encoded `response_type=code`, `client_id`, `redirect_uri`, space-separated `scope`, `state`, `code_challenge_method=S256` and `code_challenge`. Request `mail.read` initially. Let the user select accounts and reduce grants. Invalid callback or unknown client fails locally at the server without redirect.
3. Accept one exact callback for this pending instance and state. Reject duplicate parameters, mismatch or both code and error. On `error=access_denied` stop. Within 60 seconds POST form-encoded `grant_type=authorization_code`, `code`, `client_id`, `redirect_uri`, `code_verifier` to `oauth/token`. The single-use code binds client, callback, challenge and grant. Store the returned pair in secure OS storage. Suppress credentials, authorization URLs, search terms and mail in logs.
4. Under the API base use `Authorization: Bearer <access_token>` and UTF-8 JSON unless specified. GET `accounts`, select an authorized account, then GET `messages?account_id=a1&limit=50`. GET `messages/m1` for the body. Search with `messages?account_id=a1&q=Hello` across subject, sender and body. Repeat per authorized account. If none is readable, offer authorization again.
5. With drafts and separate send consent, POST `drafts` using the `createDraft` example. Review the final version and recipients. After an explicit tap, POST `drafts/d1/send` with `{}`, a new key and the quoted current version. Poll the returned operation as described below.

### Optional Web pairing

Only with `pairing`, scan a QR displayed in an authenticated Web session. Its entire payload is an opaque one-use reference (128 random bits, base64url, 120 seconds from issue). Select the instance separately. Append `pairing_ref` to the same browser authorization request. The first valid request atomically binds the reference to that Web session, client, callback, state and device's PKCE challenge. Show instance, client, requested accounts and scopes on both sides. Compare the first 10 challenge characters and require Web confirmation before issuing the normal callback. Reject mismatch, cancellation, expiry or replay, invalidate the reference and restart with fresh state and verifier. Never put tokens in QR. Without pairing use the ordinary browser flow.

### Grant lifetime and boundaries

Access lasts 900 seconds (`expires_in`). Refresh expires after 30 days idle or 90 days from grant, whichever comes first. Serialize refresh per device. POST form `grant_type=refresh_token`, `client_id`, `refresh_token` to the token endpoint. Atomically replace both tokens. Reuse revokes the grant family. After an ambiguous refresh, authorize again. On logout POST form `client_id` and `token` (latest refresh token) to `oauth/revoke`. Return 200 even for an inactive token. Revoke the device family, cursors and subscriptions immediately. Clear local credentials even on network failure and direct the user to revoke in Web if unconfirmed.

Web lists devices, grants and last access and allows revocation. Recheck device, account, scopes and policy on **every** lookup, event, replay and write. Token scope is a ceiling. Intersect it with each account's scopes. Bind IDs to their owning account, including identities, parent folders, source messages and uploads. Never accept provider or MCP credentials. No delegation, administration, permanent deletion or upstream removal (`archive.remove_remote` reserved). On grant loss stop sync, lock affected data, purge bodies, attachments and indexes and show pending work counts. Offline clients lock at local grant expiry and revalidate on reconnect.

| Scope | Allowed operations |
| --- | --- |
| mail.read | Accounts, folders, summaries, search, body, changes and wake subscriptions |
| mail.attachments | Download with mail.read, including optional raw |
| mail.modify | Set read and starred flags |
| mail.organize | Create or rename folders and manage membership |
| mail.draft | Create, read, edit and upload to drafts |
| mail.send | Separate consent to send and query status |

## Snapshot, changes and reading

IDs and cursors are opaque. Use UTC RFC 3339 times. List newest first by `received_at`, then ID descending. Limit defaults to 50, maximum 200. Filters include `folder_id`, `unread`, `starred`, `q`, inclusive `after` and exclusive `before`. GET `folders?account_id=a1` for the tree. Group sent mail by account and months by instance timezone.

- Start an unfiltered snapshot per account. Freeze its initial watermark, repeat identical parameters with `page=next_page` until null. Only that final unfiltered page with `sync` yields a non-null `sync_cursor`. Filtered pages and cache windows never advance it. Fetch folders after the watermark is established. Without sync, refresh snapshots on foreground.
- GET `changes?cursor=c1` with the device-grant/account cursor. The server commits events with each mutation. Apply in order, deduplicate by event_id and ignore older versions. For message.upsert refetch detail, for folder.upsert refresh folders. For message.remove or folder.remove remove only the visible entry and retain its version as a tombstone. Commit the page and next_cursor together after successful application. Immediately continue on has_more. On 410 rebuild from a fresh snapshot while preserving pending operations and drafts.
- `archive_state` (pending/stored/failed), `remote_state` (present/removed/unknown), folder membership and local cache are independent. A stored original remains readable after remote removal. Cache recent bodies for 30 days by default, older mail and files on demand.
- Disable scripts and remote resources by default. Resolve inline content_id through the authorized attachment route. Treat names as untrusted hints and stream by Content-Type. GET `messages/m1/attachments/f1` or, with raw capability, `messages/m1/raw` for message/rfc822. Both require both read and attachment grants.

## Writes and delivery

For each API mutation persist a fresh random `Idempotency-Key` before transmission. Bind it to device, account and operation. For 24 hours reject differing target, version or payload under that key with 409. Compare parsed fields and file bytes, excluding multipart boundaries. Serialize concurrent duplicates and return the original result before checking a now-stale version, after permission checks. After expiry reconcile before further action. Existing objects require `If-Match` such as `"3"`; missing headers give 400. Rebase changes with a new key.

- PATCH `messages/m1/flags` with target booleans in object order. POST `folders` or PATCH `folders/b1`. PUT or DELETE `messages/m1/folders/b1` uses the message version. After 204 refetch the message. Membership changes never alter the original or upstream copy.
- With `drafts`, select an account identity. For replies prefer the receiving identity. Supply both source_message_id and mode (reply/reply_all/forward) or neither. PATCH only changed fields. On conflict keep both copies. POST multipart field `file` to `drafts/d1/attachments` within max_attachment_bytes per file. Use the returned draft version. The example progresses from 1 to 2 after editing and 3 after upload.
- With `send`, verify can_send and all To/Cc/Bcc recipients, subject, body and attachments. External links only prefill editable drafts. Bind confirmation to the exact version. The server rechecks the identity and policy, locks the draft and durably reserves one operation per account, draft and version before dispatch, across devices and keys. Never expire this uniqueness guard with the 24-hour cache. A duplicate submission returns the same operation ID.
- 202 starts queued → sending → sent, failed or unknown. GET `sends/s1`, or GET `sends?draft_id=d1&version=3` after a lost response. Retain status with the draft. Sent means upstream acceptance only. Failed requires definite rejection and unlocks editing. Retry only as a newly confirmed version. Unknown may have reached upstream. Keep the record and locked draft for manual reconciliation. Never automatically resend after timeout, unknown or inconclusive lookup.

## Notifications and compatibility

With sync and notifications, POST `subscriptions` per account for the current device. The server binds the APNs token to the device and registered client. A new registration replaces the previous one for that account and device. Renew before expires_at and on token change. DELETE `subscriptions/n1` to disable. The custom wake data contains only an opaque event_id. Show a generic alert. Fetch changes on foreground even if no wake arrives. Show details only after unlock, permission checks and successful fetch.

API errors contain error.code, retryable and request_id. OAuth form errors use a string error. Never echo secrets or content. Correct 400 input. Refresh once on 401 then reauthorize. Stop on 403 and recheck grants. Treat 404 as invisible. Resolve 409 key conflicts, reset 410 cursors, refetch on 412 and reduce 413 uploads. Observe Retry-After seconds on 429. Back off reads on 5xx and reconcile writes first. A retry hint never overrides send safety.

Ignore unknown response fields. Disable unadvertised capabilities (`x-capability`), require all `x-required-scopes`, and treat unknown states conservatively. Only optional additions within v1. Run breaking versions alongside v1 with announced migration and retirement dates.

## Minimal client and synthetic loopback

The [Python walkthrough](examples/client.py) uses the standard library. Resolve relative paths from discovery and capture the final browser Location without following the 302. Supply the registered client and callback and use tokens and cursors from this session. Fixed JSON values are for validation only. Generate fresh state and verifier for every attempt. GET `drafts/{id}` after creation and review its contents. Use the current version (`"1"` here) for immediate submission. The JSON example uses `"3"` after editing and uploading.

**Synthetic server test only.** Use client `test` with the instance base plus `callback`. Select personal account a and grant mail.read, mail.draft and mail.send. The browser sees HTML before consent yields a 302. In the signed-in `client-web/devices` page find the device_id returned with the tokens, enter the draft ID, review recipients, content and version, confirm and submit within 60 seconds. On 403 check the grant and confirmation. This Web step falls outside v1. The send capability alone does not explain how to confirm. Never automate approval or probe sending in production.

See [acceptance notes and limits](examples/NOTES.md). After the offline check below, reproduction requires cached Go dependencies, Go 1.24 and trusted synthetic server sources. The two tests require a compatible server with internal/httpapi startPilot and cmd/mailhub personal test helpers. The personal test uses the actual Web forms with temporary fixture credentials and a local account. It skips provider verification and delivery. A Go overlay loads the test without editing the server tree. Only the test process trusts the supplied loopback certificate.

```sh
# From the protocol/ directory with the Python environment activated
umask 077
export TMPDIR="$HOME/.tmp/letterroost-check-$(date -u +%Y%m%d)"
mkdir -p "$TMPDIR"
sh _loopback/test.sh ..
```

## Check offline

From this directory in an isolated Python 3.11+ environment run:

```sh
python -m pip install -r requirements.txt
python check.py
```

Installation needs packages. The check itself needs no server. Exchanges use operationId, decoded parameters and bodies, omit bearer credentials and represent binary samples as ASCII bytes. Cases are independent, including alternate failures. The check validates OpenAPI, shapes, selected cross-request invariants and rejection cases. Callback checks also reject duplicate fields, fragments and simultaneous success and error.

Adapted from [LetterRoost contributors, client protocol](https://github.com/nil-err/letterroost-protocol) under [CC BY 4.0](LICENSES/CC-BY-4.0.txt). Local test paths were updated for this repository.
