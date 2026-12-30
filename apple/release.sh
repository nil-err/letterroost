#!/usr/bin/env bash
# Parameterized Apple release script for LetterRoost (macOS Developer ID + Sparkle 2, iOS TestFlight).
# Contains zero hardcoded domains, Team IDs, signing identities, provisioning UUIDs, or credentials.
# All release-specific configuration is injected via CLI flags or environment variables, and temporary
# XcodeGen overlays are cleaned up on exit so tracked repository files stay untouched.
set -euo pipefail
umask 077

export PATH="/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin:${PATH:-}"

APPLE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_PATH="${APPLE_DIR}/LetterRoost.xcodeproj"
LOCK_DIR="${PROJECT_PATH}.release-lock"
MACOS_ENTITLEMENTS="${APPLE_DIR}/Resources/macOS.entitlements"

CHANNEL=""
VERSION=""
BUILD_NUMBER=""
RELEASE_NOTES=""
OPT_FEED_OUT_DIR=""
OPT_BUNDLE_ID=""
OPT_TEAM_ID=""
OPT_BASE_URL=""
OPT_SU_FEED_URL=""
OPT_SU_PUBLIC_ED_KEY=""
OPT_SIGN_UPDATE=""
OPT_TESTFLIGHT_URL=""
OPT_MIN_OS_MACOS=""
OPT_MIN_OS_IOS=""
DRY_RUN=0

WORK_DIR=""
LOCK_ACQUIRED=0
GENERATED_PROJECT=0
HAD_IOS_PLIST=0
HAD_MACOS_PLIST=0

usage() {
  cat <<'EOF'
Usage:
  apple/release.sh \
    --channel macos-notarize|ios-testflight|both \
    --version <X.Y.Z> \
    --build-number <positive-int> \
    [--notes <release-notes>] \
    [--feed-out-dir <dir>] \
    [--bundle-id <reverse-dns-id>] \
    [--team-id <10-char-team-id>] \
    [--base-url <https://.../releases>] \
    [--su-feed-url <https://.../appcast.xml>] \
    [--su-public-ed-key <base64-ed25519-pubkey>] \
    [--sign-update <command-path>] \
    [--testflight-url <itms-beta://|https://testflight.apple.com/...>] \
    [--min-os-macos <14.0>] \
    [--min-os-ios <17.0>] \
    [--dry-run | --print-plan]

Environment variables (used when corresponding CLI flags are omitted):
  PRODUCT_BUNDLE_IDENTIFIER / BUNDLE_ID
  APPLE_TEAM_ID
  RELEASE_BASE_URL
  LETTERROOST_SU_FEED_URL
  LETTERROOST_SU_PUBLIC_ED_KEY / SPARKLE_PUBLIC_ED_KEY
  SIGN_UPDATE_CMD / SPARKLE_SIGN_WRAPPER / SPARKLE_DIR
  SPARKLE_ACCOUNT
  FEED_OUTPUT_DIR
  MACOS_DEVELOPER_ID_SHA1
  IOS_DISTRIBUTION_SHA1
  IOS_MAIN_PROFILE_UUID
  ASC_API_KEY_ID
  ASC_API_ISSUER_ID (or ASC_API_ISSUER)
  ASC_API_KEY_PATH (default: ~/.appstoreconnect/private_keys/AuthKey_<ASC_API_KEY_ID>.p8)
  MACOS_MIN_OS / IOS_MIN_OS / TESTFLIGHT_URL
EOF
}

die() {
  printf '[ERROR] %s\n' "$*" >&2
  exit 1
}

info() {
  printf '[INFO]  %s\n' "$*"
}

cleanup() {
  local rc=$?
  if [[ "$GENERATED_PROJECT" -eq 1 && -d "$PROJECT_PATH" ]]; then
    rm -rf "$PROJECT_PATH" || true
  fi
  if [[ "$GENERATED_PROJECT" -eq 1 ]]; then
    if [[ "$HAD_IOS_PLIST" -eq 0 && -f "${APPLE_DIR}/Resources/iOS-Info.plist" ]]; then
      rm -f "${APPLE_DIR}/Resources/iOS-Info.plist" || true
    fi
    if [[ "$HAD_MACOS_PLIST" -eq 0 && -f "${APPLE_DIR}/Resources/macOS-Info.plist" ]]; then
      rm -f "${APPLE_DIR}/Resources/macOS-Info.plist" || true
    fi
  fi
  if [[ "$LOCK_ACQUIRED" -eq 1 && -d "$LOCK_DIR" ]]; then
    rmdir "$LOCK_DIR" 2>/dev/null || true
  fi
  if [[ -n "$WORK_DIR" && -d "$WORK_DIR" ]]; then
    rm -rf "$WORK_DIR" || true
  fi
  exit "$rc"
}
trap cleanup EXIT INT TERM

# ----------------------------
# 1. Argument parsing
# ----------------------------
while [[ $# -gt 0 ]]; do
  case "$1" in
    --channel)
      [[ $# -ge 2 ]] || die "--channel requires a value"
      CHANNEL="$2"; shift 2 ;;
    --version)
      [[ $# -ge 2 ]] || die "--version requires a value"
      VERSION="$2"; shift 2 ;;
    --build-number)
      [[ $# -ge 2 ]] || die "--build-number requires a value"
      BUILD_NUMBER="$2"; shift 2 ;;
    --notes)
      [[ $# -ge 2 ]] || die "--notes requires a value"
      RELEASE_NOTES="$2"; shift 2 ;;
    --feed-out-dir)
      [[ $# -ge 2 ]] || die "--feed-out-dir requires a value"
      OPT_FEED_OUT_DIR="$2"; shift 2 ;;
    --bundle-id)
      [[ $# -ge 2 ]] || die "--bundle-id requires a value"
      OPT_BUNDLE_ID="$2"; shift 2 ;;
    --team-id)
      [[ $# -ge 2 ]] || die "--team-id requires a value"
      OPT_TEAM_ID="$2"; shift 2 ;;
    --base-url)
      [[ $# -ge 2 ]] || die "--base-url requires a value"
      OPT_BASE_URL="$2"; shift 2 ;;
    --su-feed-url)
      [[ $# -ge 2 ]] || die "--su-feed-url requires a value"
      OPT_SU_FEED_URL="$2"; shift 2 ;;
    --su-public-ed-key)
      [[ $# -ge 2 ]] || die "--su-public-ed-key requires a value"
      OPT_SU_PUBLIC_ED_KEY="$2"; shift 2 ;;
    --sign-update)
      [[ $# -ge 2 ]] || die "--sign-update requires a value"
      OPT_SIGN_UPDATE="$2"; shift 2 ;;
    --testflight-url)
      [[ $# -ge 2 ]] || die "--testflight-url requires a value"
      OPT_TESTFLIGHT_URL="$2"; shift 2 ;;
    --min-os-macos)
      [[ $# -ge 2 ]] || die "--min-os-macos requires a value"
      OPT_MIN_OS_MACOS="$2"; shift 2 ;;
    --min-os-ios)
      [[ $# -ge 2 ]] || die "--min-os-ios requires a value"
      OPT_MIN_OS_IOS="$2"; shift 2 ;;
    --dry-run|--print-plan)
      DRY_RUN=1; shift ;;
    -h|--help)
      usage; exit 0 ;;
    *)
      die "Unknown argument: $1" ;;
  esac
done

# ----------------------------
# 2. Resolve effective configuration
# ----------------------------
case "$CHANNEL" in
  macos-notarize|ios-testflight|both) ;;
  *) die "--channel must be macos-notarize, ios-testflight, or both (got: '${CHANNEL}')" ;;
esac

[[ "$VERSION" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || \
  die "--version must match X.Y.Z without leading zeros (got: '${VERSION}')"

[[ "$BUILD_NUMBER" =~ ^[1-9][0-9]*$ ]] || \
  die "--build-number must be a positive integer (got: '${BUILD_NUMBER}')"

if [[ -z "$RELEASE_NOTES" ]]; then
  RELEASE_NOTES="LetterRoost v${VERSION} (build ${BUILD_NUMBER})"
fi

BUNDLE_ID="${OPT_BUNDLE_ID:-${PRODUCT_BUNDLE_IDENTIFIER:-${BUNDLE_ID:-}}}"
APPLE_TEAM_ID="${OPT_TEAM_ID:-${APPLE_TEAM_ID:-}}"
RELEASE_BASE_URL="${OPT_BASE_URL:-${RELEASE_BASE_URL:-}}"
RELEASE_BASE_URL="${RELEASE_BASE_URL%/}"
LETTERROOST_SU_FEED_URL="${OPT_SU_FEED_URL:-${LETTERROOST_SU_FEED_URL:-}}"
if [[ -z "$LETTERROOST_SU_FEED_URL" && -n "$RELEASE_BASE_URL" ]]; then
  LETTERROOST_SU_FEED_URL="${RELEASE_BASE_URL}/appcast.xml"
elif [[ -z "$RELEASE_BASE_URL" && "$LETTERROOST_SU_FEED_URL" == */* ]]; then
  RELEASE_BASE_URL="${LETTERROOST_SU_FEED_URL%/*}"
fi
LETTERROOST_SU_PUBLIC_ED_KEY="${OPT_SU_PUBLIC_ED_KEY:-${LETTERROOST_SU_PUBLIC_ED_KEY:-${SPARKLE_PUBLIC_ED_KEY:-}}}"
SIGN_UPDATE_CMD="${OPT_SIGN_UPDATE:-${SIGN_UPDATE_CMD:-${SPARKLE_SIGN_WRAPPER:-${SPARKLE_DIR:-${HOME}/.local/opt/sparkle}/bin/sign_update}}}"
SPARKLE_ACCOUNT="${SPARKLE_ACCOUNT:-}"
FEED_OUT_DIR="${OPT_FEED_OUT_DIR:-${FEED_OUTPUT_DIR:-}}"
MACOS_DEVELOPER_ID_SHA1="$(printf '%s' "${MACOS_DEVELOPER_ID_SHA1:-}" | tr 'a-f' 'A-F')"
IOS_DISTRIBUTION_SHA1="$(printf '%s' "${IOS_DISTRIBUTION_SHA1:-}" | tr 'a-f' 'A-F')"
IOS_MAIN_PROFILE_UUID="$(printf '%s' "${IOS_MAIN_PROFILE_UUID:-}" | tr 'a-f' 'A-F')"
ASC_API_KEY_ID="${ASC_API_KEY_ID:-}"
ASC_API_ISSUER_ID="${ASC_API_ISSUER_ID:-${ASC_API_ISSUER:-}}"
ASC_API_KEY_PATH="${ASC_API_KEY_PATH:-${HOME}/.appstoreconnect/private_keys/AuthKey_${ASC_API_KEY_ID}.p8}"
TESTFLIGHT_URL="${OPT_TESTFLIGHT_URL:-${TESTFLIGHT_URL:-itms-beta://}}"
MACOS_MIN_OS="${OPT_MIN_OS_MACOS:-${MACOS_MIN_OS:-14.0}}"
IOS_MIN_OS="${OPT_MIN_OS_IOS:-${IOS_MIN_OS:-17.0}}"

WANT_MACOS=0
WANT_IOS=0
if [[ "$CHANNEL" == "macos-notarize" || "$CHANNEL" == "both" ]]; then
  WANT_MACOS=1
fi
if [[ "$CHANNEL" == "ios-testflight" || "$CHANNEL" == "both" ]]; then
  WANT_IOS=1
fi

# ----------------------------
# 3. Input validation gates
# ----------------------------
validate_bundle_id() {
  local bid="$1"
  [[ -n "$bid" ]] || die "BUNDLE_ID / PRODUCT_BUNDLE_IDENTIFIER is required"
  local lower
  lower="$(printf '%s' "$bid" | tr 'A-Z' 'a-z')"
  if [[ "$lower" == org.example.* || "$lower" == com.example.* || "$lower" == *.example || "$lower" == *.example.* || "$lower" == *invalid* ]]; then
    die "Refusing placeholder Bundle ID for release signing: '${bid}'"
  fi
  if [[ "$bid" =~ ^(TBD_|REPLACE_ME|TODO) ]] || [[ "$bid" =~ \<.*\> ]]; then
    die "Refusing unresolved placeholder Bundle ID: '${bid}'"
  fi
  [[ "$bid" =~ ^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$ ]] || \
    die "Invalid reverse-DNS Bundle ID: '${bid}'"
}

validate_https_url() {
  local label="$1"
  local url="$2"
  [[ -n "$url" ]] || die "${label} is required"
  python3 - "$label" "$url" <<'PY'
import re
import sys
from urllib.parse import urlsplit

label, val = sys.argv[1], sys.argv[2]
if not val.startswith("https://") or re.search(r"[\s\\?#\x00-\x1f\x7f]", val):
    sys.exit(f"{label} must be a clean https:// URL (got: {val})")
parsed = urlsplit(val)
host = (parsed.hostname or "").rstrip(".").lower()
if (
    parsed.username is not None
    or parsed.password is not None
    or parsed.port == 0
    or not host
    or not re.fullmatch(r"[a-z0-9.-]+", host)
    or re.search(r"(^|\.)(example\.(com|org|net)|example|invalid|localhost)$", host)
):
    sys.exit(f"{label} host '{host}' is not allowed for production release")
PY
}

validate_ed25519_pubkey() {
  local key="$1"
  [[ -n "$key" ]] || die "LETTERROOST_SU_PUBLIC_ED_KEY / SPARKLE_PUBLIC_ED_KEY is required"
  python3 - "$key" <<'PY'
import base64
import binascii
import sys

raw = sys.argv[1].strip()
try:
    decoded = base64.b64decode(raw, validate=True)
except (binascii.Error, ValueError):
    sys.exit("SUPublicEDKey is not valid base64")
if len(decoded) != 32:
    sys.exit(f"SUPublicEDKey must decode to 32 bytes (got {len(decoded)})")
PY
}

validate_testflight_url() {
  local url="$1"
  python3 - "$url" <<'PY'
import sys
from urllib.parse import urlsplit

val = sys.argv[1]
u = urlsplit(val)
if u.scheme == "itms-beta":
    sys.exit(0)
if u.scheme == "https" and (u.hostname or "").lower() == "testflight.apple.com":
    sys.exit(0)
sys.exit(f"TESTFLIGHT_URL must use itms-beta:// or https://testflight.apple.com (got: {val})")
PY
}

validate_bundle_id "$BUNDLE_ID"
[[ "$APPLE_TEAM_ID" =~ ^[A-Z0-9]{10}$ ]] || die "APPLE_TEAM_ID must be a 10-character Apple Team ID"
[[ -n "$FEED_OUT_DIR" ]] || die "--feed-out-dir or FEED_OUTPUT_DIR is required"

if [[ "$WANT_MACOS" -eq 1 ]]; then
  [[ "$MACOS_DEVELOPER_ID_SHA1" =~ ^[A-F0-9]{40}$ ]] || \
    die "MACOS_DEVELOPER_ID_SHA1 must be a 40-char SHA-1 hex string"
  validate_https_url "RELEASE_BASE_URL" "$RELEASE_BASE_URL"
  validate_https_url "LETTERROOST_SU_FEED_URL" "$LETTERROOST_SU_FEED_URL"
  validate_ed25519_pubkey "$LETTERROOST_SU_PUBLIC_ED_KEY"
  [[ -n "$SIGN_UPDATE_CMD" ]] || die "SIGN_UPDATE_CMD / SPARKLE_SIGN_WRAPPER is required"
  [[ -f "$MACOS_ENTITLEMENTS" ]] || die "Missing macOS entitlements file: ${MACOS_ENTITLEMENTS}"
fi

if [[ "$WANT_IOS" -eq 1 ]]; then
  [[ "$IOS_DISTRIBUTION_SHA1" =~ ^[A-F0-9]{40}$ ]] || \
    die "IOS_DISTRIBUTION_SHA1 must be a 40-char SHA-1 hex string"
  [[ "$IOS_MAIN_PROFILE_UUID" =~ ^[A-F0-9]{8}(-[A-F0-9]{4}){3}-[A-F0-9]{12}$ ]] || \
    die "IOS_MAIN_PROFILE_UUID must be a valid provisioning profile UUID"
  validate_testflight_url "$TESTFLIGHT_URL"
fi

if [[ "$DRY_RUN" -eq 1 ]]; then
  cat <<EOF
================================================================================
LETTERROOST APPLE RELEASE PLAN (DRY-RUN)
================================================================================
Channel            : ${CHANNEL}
Version / Build    : ${VERSION} (${BUILD_NUMBER})
Bundle ID          : ${BUNDLE_ID}
Apple Team ID      : ${APPLE_TEAM_ID}
Feed Output Dir    : ${FEED_OUT_DIR}
macOS Notarize     : ${WANT_MACOS} (min_os=${MACOS_MIN_OS}, feed=${LETTERROOST_SU_FEED_URL:-<none>})
iOS TestFlight     : ${WANT_IOS} (min_os=${IOS_MIN_OS}, testflight_url=${TESTFLIGHT_URL})
Release Notes      : ${RELEASE_NOTES}
================================================================================
EOF
  exit 0
fi

# ----------------------------
# 4. macOS host & credential preflight (never echo secrets)
# ----------------------------
[[ "$(uname -s)" == "Darwin" ]] || die "Release build/sign requires macOS (current host: $(uname -s))"

DEVELOPER_DIR_CFG="${DEVELOPER_DIR:-}"
if [[ -z "$DEVELOPER_DIR_CFG" ]]; then
  unset DEVELOPER_DIR
  DEVELOPER_DIR_CFG="$(xcode-select -p)" || die "Cannot determine active Xcode path via xcode-select -p"
fi
DEVELOPER_DIR_CFG="${DEVELOPER_DIR_CFG%/}"
if [[ "$DEVELOPER_DIR_CFG" == *.app ]]; then
  DEVELOPER_DIR_CFG="${DEVELOPER_DIR_CFG}/Contents/Developer"
fi
export DEVELOPER_DIR="$DEVELOPER_DIR_CFG"
export SDKROOT="$(xcrun --show-sdk-path)"
[[ -n "$SDKROOT" && -d "$SDKROOT" ]] || die "Failed to resolve SDKROOT via xcrun --show-sdk-path"

for tool in xcodegen xcodebuild codesign ditto xcrun python3 security spctl lipo shasum; do
  command -v "$tool" >/dev/null 2>&1 || die "Required tool not found in PATH: ${tool}"
done

[[ "$ASC_API_KEY_ID" =~ ^[A-Za-z0-9]+$ ]] || die "ASC_API_KEY_ID is required"
[[ -n "$ASC_API_ISSUER_ID" ]] || die "ASC_API_ISSUER_ID is required"
[[ -f "$ASC_API_KEY_PATH" && -r "$ASC_API_KEY_PATH" ]] || \
  die "Readable ASC private key file not found (set ASC_API_KEY_PATH or place AuthKey_<KEY_ID>.p8 in ~/.appstoreconnect/private_keys/)"

if [[ "$WANT_MACOS" -eq 1 ]]; then
  [[ -x "$SIGN_UPDATE_CMD" ]] || command -v "$SIGN_UPDATE_CMD" >/dev/null 2>&1 || \
    die "SIGN_UPDATE_CMD is not executable: ${SIGN_UPDATE_CMD}"
fi

# Fail fast on signing identities & iOS provisioning profile before compiling.
CODESIGN_IDENTITIES="$(security find-identity -v -p codesigning)"
if [[ "$WANT_MACOS" -eq 1 ]]; then
  python3 - "$CODESIGN_IDENTITIES" "$MACOS_DEVELOPER_ID_SHA1" "$APPLE_TEAM_ID" <<'PY'
import re
import sys

identities, sha, team = sys.argv[1], sys.argv[2], sys.argv[3]
pattern = rf'^\s*\d+\)\s+{re.escape(sha)}\s+"Developer ID Application:\s+[^\n]+\({re.escape(team)}\)"'
if not re.search(pattern, identities, re.MULTILINE):
    sys.exit("Matching Developer ID Application signing identity not found for configured SHA-1 and Team ID")
PY
  info "Preflight OK: Developer ID Application identity verified"
fi

IOS_PROFILE_NAME=""
if [[ "$WANT_IOS" -eq 1 ]]; then
  python3 - "$CODESIGN_IDENTITIES" "$IOS_DISTRIBUTION_SHA1" "$APPLE_TEAM_ID" <<'PY'
import re
import sys

identities, sha, team = sys.argv[1], sys.argv[2], sys.argv[3]
pattern = rf'^\s*\d+\)\s+{re.escape(sha)}\s+"Apple Distribution:\s+[^\n]+\({re.escape(team)}\)"'
if not re.search(pattern, identities, re.MULTILINE):
    sys.exit("Matching Apple Distribution signing identity not found for configured SHA-1 and Team ID")
PY

  IOS_PROFILE_NAME="$(python3 - "$IOS_MAIN_PROFILE_UUID" "$BUNDLE_ID" "$APPLE_TEAM_ID" "$IOS_DISTRIBUTION_SHA1" <<'PY'
from datetime import datetime, timezone
import hashlib
from pathlib import Path
import plistlib
import subprocess
import sys

target_uuid, bundle_id, team_id, cert_sha1 = sys.argv[1:5]
library = Path.home() / "Library"
search_dirs = [
    library / "Developer/Xcode/UserData/Provisioning Profiles",
    library / "MobileDevice/Provisioning Profiles",
]
matched = None
for directory in search_dirs:
    if not directory.is_dir():
        continue
    for path in sorted(directory.glob("*.mobileprovision")):
        proc = subprocess.run(
            ["security", "cms", "-D", "-i", str(path)],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
        if proc.returncode != 0:
            if path.stem.upper() == target_uuid:
                sys.exit(f"Failed to decode provisioning profile: {path}")
            continue
        profile = plistlib.loads(proc.stdout)
        if str(profile.get("UUID", "")).upper() == target_uuid:
            if matched is not None and matched != profile:
                sys.exit(f"Conflicting installed provisioning profiles for UUID {target_uuid}")
            matched = profile

if matched is None:
    sys.exit(f"Installed provisioning profile not found for UUID {target_uuid}")

entitlements = matched.get("Entitlements", {})
app_id_full = str(entitlements.get("application-identifier", ""))
prefix, _, actual_bundle_id = app_id_full.partition(".")
if actual_bundle_id != bundle_id or prefix not in matched.get("ApplicationIdentifierPrefix", []):
    sys.exit(f"Provisioning profile App ID mismatch (expected {bundle_id}, got {app_id_full})")
if matched.get("TeamIdentifier") != [team_id] or entitlements.get("com.apple.developer.team-identifier") != team_id:
    sys.exit("Provisioning profile Team ID mismatch")
if "iOS" not in matched.get("Platform", []):
    sys.exit("Provisioning profile does not target iOS")
expires = matched["ExpirationDate"]
if expires.tzinfo is None:
    expires = expires.replace(tzinfo=timezone.utc)
if expires <= datetime.now(timezone.utc):
    sys.exit("Provisioning profile has expired")
if entitlements.get("get-task-allow") is not False:
    sys.exit("Provisioning profile must have get-task-allow=false")
if entitlements.get("beta-reports-active") is not True:
    sys.exit("Provisioning profile must have beta-reports-active=true for TestFlight")
if "ProvisionedDevices" in matched or matched.get("ProvisionsAllDevices"):
    sys.exit("Provisioning profile is not an App Store distribution profile")
if "com.apple.security.application-groups" in entitlements:
    sys.exit("Provisioning profile must not contain com.apple.security.application-groups")
cert_match = any(
    hashlib.sha1(der).hexdigest().upper() == cert_sha1
    for der in matched.get("DeveloperCertificates", [])
)
if not cert_match:
    sys.exit("Provisioning profile does not include the selected Apple Distribution certificate")

name = str(matched.get("Name", "")).strip()
if not name:
    sys.exit("Provisioning profile has empty Name")
print(name)
PY
)"
  info "Preflight OK: Apple Distribution identity and iOS profile verified (${IOS_PROFILE_NAME})"
fi

# ----------------------------
# 5. Prepare isolated work dir, project lock, and temporary XcodeGen overlay
# ----------------------------
mkdir -p "$FEED_OUT_DIR"
FEED_OUT_DIR="$(cd "$FEED_OUT_DIR" && pwd -P)"
WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/letterroost-apple-release.XXXXXX")"
chmod 700 "$WORK_DIR"

if ! mkdir "$LOCK_DIR" 2>/dev/null; then
  die "Another release build is currently generating ${PROJECT_PATH} (lock: ${LOCK_DIR})"
fi
LOCK_ACQUIRED=1

if [[ -e "$PROJECT_PATH" || -L "$PROJECT_PATH" ]]; then
  die "Existing ${PROJECT_PATH} found; remove or relocate it before running release.sh"
fi

if [[ -f "${APPLE_DIR}/Resources/iOS-Info.plist" ]]; then
  HAD_IOS_PLIST=1
fi
if [[ -f "${APPLE_DIR}/Resources/macOS-Info.plist" ]]; then
  HAD_MACOS_PLIST=1
fi

RELEASE_SPEC="${WORK_DIR}/ReleaseSpec.json"
python3 - "$APPLE_DIR" "$RELEASE_SPEC" \
  "$BUNDLE_ID" "$APPLE_TEAM_ID" "$VERSION" "$BUILD_NUMBER" \
  "$WANT_MACOS" "$LETTERROOST_SU_FEED_URL" "$LETTERROOST_SU_PUBLIC_ED_KEY" \
  "$WANT_IOS" "$IOS_DISTRIBUTION_SHA1" "$IOS_PROFILE_NAME" <<'PY'
import json
from pathlib import Path
import sys

(
    apple_dir,
    spec_path,
    bundle_id,
    team_id,
    version,
    build_number,
    want_macos,
    su_feed_url,
    su_public_ed_key,
    want_ios,
    ios_dist_sha1,
    ios_profile_name,
) = sys.argv[1:13]

targets = {}
if want_macos == "1":
    targets["LetterRoostMac"] = {
        "settings": {
            "configs": {
                "Release": {
                    "PRODUCT_BUNDLE_IDENTIFIER": bundle_id,
                    "MARKETING_VERSION": version,
                    "CURRENT_PROJECT_VERSION": build_number,
                    "LETTERROOST_SU_FEED_URL": su_feed_url,
                    "LETTERROOST_SU_PUBLIC_ED_KEY": su_public_ed_key,
                    "ENABLE_HARDENED_RUNTIME": "YES",
                    "ENABLE_APP_SANDBOX": "NO",
                    "CODE_SIGNING_ALLOWED": "NO",
                    "CODE_SIGNING_REQUIRED": "NO",
                    "ARCHS": "arm64",
                    "ONLY_ACTIVE_ARCH": "NO",
                }
            }
        }
    }

if want_ios == "1":
    targets["LetterRoost"] = {
        "settings": {
            "configs": {
                "Release": {
                    "PRODUCT_BUNDLE_IDENTIFIER": bundle_id,
                    "MARKETING_VERSION": version,
                    "CURRENT_PROJECT_VERSION": build_number,
                    "DEVELOPMENT_TEAM": team_id,
                    "CODE_SIGN_STYLE": "Manual",
                    "CODE_SIGNING_ALLOWED": "YES",
                    "CODE_SIGNING_REQUIRED": "YES",
                    "CODE_SIGN_IDENTITY": ios_dist_sha1,
                    "PROVISIONING_PROFILE_SPECIFIER": ios_profile_name,
                }
            }
        }
    }

spec = {
    "include": [
        {
            "path": str((Path(apple_dir) / "project.yml").resolve()),
            "relativePaths": False,
        }
    ],
    "targets": targets,
}
Path(spec_path).write_text(json.dumps(spec, indent=2) + "\n", encoding="utf-8")
PY

GENERATED_PROJECT=1
info "Generating temporary Xcode project via xcodegen (SDKROOT=${SDKROOT})"
(cd "$APPLE_DIR" && xcodegen generate --spec "$RELEASE_SPEC" --project-root "$APPLE_DIR" --project "$APPLE_DIR")

# ----------------------------
# 6. Helper: verify signed macOS app bundle
# ----------------------------
verify_macos_app() {
  local app_path="$1"
  local require_stapled="$2"

  python3 - "$app_path" "$BUNDLE_ID" "$APPLE_TEAM_ID" "$VERSION" "$BUILD_NUMBER" \
    "$LETTERROOST_SU_FEED_URL" "$LETTERROOST_SU_PUBLIC_ED_KEY" "$MACOS_DEVELOPER_ID_SHA1" <<'PY'
import hashlib
from pathlib import Path
import plistlib
import subprocess
import sys
import tempfile

app = Path(sys.argv[1])
bundle_id, team_id, version, build_number, feed_url, pub_key, cert_sha1 = sys.argv[2:9]

def run(*args):
    proc = subprocess.run(args, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if proc.returncode != 0:
        sys.exit(f"{args[0]} failed: {proc.stderr.decode(errors='replace').strip()}")
    return proc

info = plistlib.loads((app / "Contents/Info.plist").read_bytes())
expected_info = {
    "CFBundleIdentifier": bundle_id,
    "CFBundleExecutable": "LetterRoost",
    "CFBundleShortVersionString": version,
    "CFBundleVersion": build_number,
    "SUFeedURL": feed_url,
    "SUPublicEDKey": pub_key,
}
for k, v in expected_info.items():
    if str(info.get(k, "")) != v:
        sys.exit(f"macOS Info.plist mismatch for {k}: expected '{v}', got '{info.get(k)}'")

archs = run("lipo", "-archs", str(app / "Contents/MacOS/LetterRoost")).stdout.decode().strip()
if archs != "arm64":
    sys.exit(f"Expected arm64-only macOS binary, got: {archs}")

run("codesign", "--verify", "--deep", "--strict", "-R=anchor apple generic", str(app))
sig_lines = run("codesign", "--display", "--verbose=4", str(app)).stderr.decode(errors="replace").splitlines()
if f"Identifier={bundle_id}" not in sig_lines:
    sys.exit("macOS codesign Identifier mismatch")
if f"TeamIdentifier={team_id}" not in sig_lines:
    sys.exit("macOS codesign TeamIdentifier mismatch")
if not any("flags=" in line and "runtime" in line for line in sig_lines):
    sys.exit("macOS binary missing Hardened Runtime flag")
if not any(line.startswith("Timestamp=") for line in sig_lines):
    sys.exit("macOS binary missing secure timestamp")
if not any(line.startswith("Authority=Developer ID Application: ") for line in sig_lines):
    sys.exit("macOS binary not signed with Developer ID Application")

with tempfile.TemporaryDirectory() as cert_dir:
    prefix = Path(cert_dir) / "cert-"
    run("codesign", "--display", f"--extract-certificates={prefix}", str(app))
    leaf_sha1 = hashlib.sha1((Path(cert_dir) / "cert-0").read_bytes()).hexdigest().upper()
    if leaf_sha1 != cert_sha1:
        sys.exit(f"macOS leaf certificate SHA-1 mismatch (expected {cert_sha1}, got {leaf_sha1})")

ent_xml = run("codesign", "--display", "--entitlements", "-", "--xml", str(app)).stdout
ent = plistlib.loads(ent_xml) if ent_xml.strip() else {}
if ent.get("com.apple.security.app-sandbox"):
    sys.exit("macOS Developer ID build must not enable com.apple.security.app-sandbox")
if "com.apple.security.application-groups" in ent:
    sys.exit("macOS build must not contain com.apple.security.application-groups")
PY

  if [[ "$require_stapled" -eq 1 ]]; then
    xcrun stapler validate "$app_path"
    spctl --assess --type execute "$app_path"
  fi
}

# ----------------------------
# 7. macOS Notarize + Sparkle 2 channel
# ----------------------------
if [[ "$WANT_MACOS" -eq 1 ]]; then
  info "Verifying LetterRoostMac Release build settings"
  MAC_SETTINGS_JSON="${WORK_DIR}/mac-settings.json"
  xcodebuild -showBuildSettings -json \
    -project "$PROJECT_PATH" \
    -scheme LetterRoostMac \
    -configuration Release \
    -destination 'platform=macOS,arch=arm64' \
    -derivedDataPath "${WORK_DIR}/DerivedData-macOS" \
    -disableAutomaticPackageResolution \
    > "$MAC_SETTINGS_JSON"

  python3 - "$MAC_SETTINGS_JSON" "$BUNDLE_ID" "$VERSION" "$BUILD_NUMBER" \
    "$LETTERROOST_SU_FEED_URL" "$LETTERROOST_SU_PUBLIC_ED_KEY" <<'PY'
import json
from pathlib import Path
import sys

settings_path, bundle_id, version, build_number, feed_url, pub_key = sys.argv[1:7]
entries = json.loads(Path(settings_path).read_text(encoding="utf-8"))
matches = [e["buildSettings"] for e in entries if e.get("target") == "LetterRoostMac"]
if len(matches) != 1:
    sys.exit(f"Expected 1 LetterRoostMac target in build settings, found {len(matches)}")
bs = matches[0]
checks = {
    "CONFIGURATION": "Release",
    "PRODUCT_BUNDLE_IDENTIFIER": bundle_id,
    "MARKETING_VERSION": version,
    "CURRENT_PROJECT_VERSION": build_number,
    "ENABLE_HARDENED_RUNTIME": "YES",
    "ENABLE_APP_SANDBOX": "NO",
    "LETTERROOST_SU_FEED_URL": feed_url,
    "LETTERROOST_SU_PUBLIC_ED_KEY": pub_key,
}
for k, v in checks.items():
    if bs.get(k) != v:
        sys.exit(f"LetterRoostMac Release setting {k} mismatch: expected '{v}', got '{bs.get(k)}'")
PY

  MAC_ARCHIVE="${WORK_DIR}/LetterRoostMac.xcarchive"
  info "Archiving LetterRoostMac (Release, macOS arm64)"
  xcodebuild archive -jobs 2 \
    -project "$PROJECT_PATH" \
    -scheme LetterRoostMac \
    -configuration Release \
    -destination 'platform=macOS,arch=arm64' \
    -derivedDataPath "${WORK_DIR}/DerivedData-macOS" \
    -disableAutomaticPackageResolution \
    -archivePath "$MAC_ARCHIVE" \
    CODE_SIGNING_ALLOWED=NO \
    CODE_SIGNING_REQUIRED=NO

  ARCHIVED_APP="${MAC_ARCHIVE}/Products/Applications/LetterRoost.app"
  [[ -d "$ARCHIVED_APP" ]] || die "Archived macOS app not found at ${ARCHIVED_APP}"

  MAC_STAGE_DIR="${WORK_DIR}/mac-stage"
  mkdir -p "$MAC_STAGE_DIR"
  STAGED_APP="${MAC_STAGE_DIR}/LetterRoost.app"
  ditto "$ARCHIVED_APP" "$STAGED_APP"

  SPARKLE_FW="${STAGED_APP}/Contents/Frameworks/Sparkle.framework"
  SPARKLE_CUR="${SPARKLE_FW}/Versions/Current"
  [[ -d "$SPARKLE_CUR" ]] || die "Sparkle.framework not embedded in ${STAGED_APP}"

  info "Signing embedded Sparkle 2 components inside-out with Developer ID + Hardened Runtime"
  for component in \
    "Autoupdate" \
    "Updater.app" \
    "XPCServices/Downloader.xpc" \
    "XPCServices/Installer.xpc"; do
    target="${SPARKLE_CUR}/${component}"
    [[ -e "$target" ]] || die "Expected Sparkle component missing: ${target}"
    codesign --force --sign "$MACOS_DEVELOPER_ID_SHA1" --options runtime --timestamp "$target"
  done
  codesign --force --sign "$MACOS_DEVELOPER_ID_SHA1" --options runtime --timestamp "$SPARKLE_FW"

  info "Signing outer LetterRoost.app with Developer ID + Hardened Runtime + entitlements"
  codesign --force --sign "$MACOS_DEVELOPER_ID_SHA1" --options runtime --timestamp \
    --entitlements "$MACOS_ENTITLEMENTS" "$STAGED_APP"

  info "Verifying signed LetterRoost.app prior to notarization"
  verify_macos_app "$STAGED_APP" 0

  SUBMISSION_ZIP="${WORK_DIR}/submission.zip"
  ditto -c -k --sequesterRsrc --keepParent "$STAGED_APP" "$SUBMISSION_ZIP"

  info "Submitting macOS archive to Apple Notary service (--wait)"
  NOTARY_JSON="${WORK_DIR}/notary-result.json"
  xcrun notarytool submit "$SUBMISSION_ZIP" \
    --key "$ASC_API_KEY_PATH" \
    --key-id "$ASC_API_KEY_ID" \
    --issuer "$ASC_API_ISSUER_ID" \
    --wait \
    --output-format json \
    > "$NOTARY_JSON"

  python3 - "$NOTARY_JSON" <<'PY'
import json
from pathlib import Path
import sys

data = json.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
status = data.get("status")
sub_id = data.get("id", "<unknown>")
print(f"[INFO]  Notarization id={sub_id} status={status}")
if status != "Accepted":
    sys.exit(f"Apple notarization did not accept submission (status={status}, id={sub_id})")
PY

  info "Stapling notarization ticket and running Gatekeeper assessment"
  xcrun stapler staple "$STAGED_APP"
  verify_macos_app "$STAGED_APP" 1

  FINAL_ZIP_NAME="LetterRoost-${VERSION}-${BUILD_NUMBER}-arm64.zip"
  STAGE_FEED_DIR="${WORK_DIR}/stage-macos-feed"
  mkdir -p "$STAGE_FEED_DIR"
  FINAL_ZIP_STAGE="${STAGE_FEED_DIR}/${FINAL_ZIP_NAME}"
  ditto -c -k --sequesterRsrc --keepParent "$STAGED_APP" "$FINAL_ZIP_STAGE"

  info "Re-verifying unpacked final notarized ZIP (${FINAL_ZIP_NAME})"
  UNPACK_VERIFY_DIR="${WORK_DIR}/mac-verify-unpack"
  mkdir -p "$UNPACK_VERIFY_DIR"
  ditto -x -k "$FINAL_ZIP_STAGE" "$UNPACK_VERIFY_DIR"
  verify_macos_app "${UNPACK_VERIFY_DIR}/LetterRoost.app" 1

  info "Signing notarized ZIP for Sparkle 2 appcast and updating feed-out"
  SIGN_ARGS=()
  if [[ -n "$SPARKLE_ACCOUNT" ]]; then
    SIGN_ARGS+=(--account "$SPARKLE_ACCOUNT")
  fi
  SIGN_ARGS+=("$FINAL_ZIP_STAGE")
  SPARKLE_SIGN_OUTPUT="$("$SIGN_UPDATE_CMD" "${SIGN_ARGS[@]}")"

  python3 - "$FINAL_ZIP_STAGE" "$FEED_OUT_DIR" "$STAGE_FEED_DIR" \
    "$VERSION" "$BUILD_NUMBER" "$RELEASE_NOTES" "$MACOS_MIN_OS" \
    "$RELEASE_BASE_URL" "$SPARKLE_SIGN_OUTPUT" <<'PY'
import base64
from datetime import datetime, timezone
from email.utils import format_datetime
import hashlib
import json
import os
from pathlib import Path
import sys
import xml.etree.ElementTree as ET

(
    zip_path_str,
    feed_out_str,
    stage_dir_str,
    version,
    build_number,
    notes,
    min_os,
    base_url,
    sign_output,
) = sys.argv[1:10]

SPARKLE_NS = "http://www.andymatuschak.org/xml-namespaces/sparkle"
ET.register_namespace("sparkle", SPARKLE_NS)

zip_path = Path(zip_path_str)
feed_out = Path(feed_out_str)
stage_dir = Path(stage_dir_str)

attrs = ET.fromstring(f'<enclosure xmlns:sparkle="{SPARKLE_NS}" {sign_output.strip()}/>').attrib
signature = attrs.get(f"{{{SPARKLE_NS}}}edSignature", "")
if len(base64.b64decode(signature, validate=True)) != 64:
    sys.exit("Invalid Sparkle EdDSA signature length (expected 64 decoded bytes)")
actual_size = zip_path.stat().st_size
if int(attrs.get("length", -1)) != actual_size:
    sys.exit(f"Sparkle sign_update length mismatch (expected {actual_size}, got {attrs.get('length')})")

digest = hashlib.sha256(zip_path.read_bytes()).hexdigest()
download_url = base_url.rstrip("/") + "/" + zip_path.name

latest_path = feed_out / "latest.json"
if latest_path.exists():
    raw_latest = latest_path.read_bytes()
    if not raw_latest:
        sys.exit("Existing latest.json is empty")
    manifest = json.loads(raw_latest)
    if not isinstance(manifest, dict) or manifest.get("schema_version") != 1:
        sys.exit("Existing latest.json has invalid schema")
    prev_mac = manifest.get("macos")
    if isinstance(prev_mac, dict) and prev_mac.get("build") is not None:
        if int(build_number) <= int(prev_mac["build"]):
            sys.exit(
                f"macOS build number must strictly increase (previous={prev_mac['build']}, current={build_number})"
            )
else:
    manifest = {"schema_version": 1}

now = datetime.now(timezone.utc).replace(microsecond=0)
timestamp = now.isoformat().replace("+00:00", "Z")

entry = {
    "version": version,
    "build": build_number,
    "notes": notes,
    "published_at": timestamp,
    "min_os": min_os,
    "download_url": download_url,
    "sha256": digest,
}

rss = ET.Element("rss", version="2.0")
channel = ET.SubElement(rss, "channel")
ET.SubElement(channel, "title").text = "LetterRoost"
item = ET.SubElement(channel, "item")
ET.SubElement(item, "title").text = version
ET.SubElement(item, "pubDate").text = format_datetime(now, usegmt=True)
ET.SubElement(item, "description", {f"{{{SPARKLE_NS}}}format": "plain-text"}).text = notes
ET.SubElement(item, f"{{{SPARKLE_NS}}}version").text = build_number
ET.SubElement(item, f"{{{SPARKLE_NS}}}shortVersionString").text = version
ET.SubElement(item, f"{{{SPARKLE_NS}}}minimumSystemVersion").text = min_os
ET.SubElement(
    item,
    "enclosure",
    {
        "url": download_url,
        "length": str(actual_size),
        "type": "application/octet-stream",
        f"{{{SPARKLE_NS}}}edSignature": signature,
    },
)
xml_bytes = ET.tostring(rss, encoding="utf-8", xml_declaration=True)
ET.fromstring(xml_bytes)

appcast_stage = stage_dir / "appcast.xml"
appcast_stage.write_bytes(xml_bytes)

manifest["macos"] = entry
manifest["updated_at"] = timestamp
latest_stage = stage_dir / "latest.json"
latest_stage.write_text(json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")

for artifact in (zip_path, appcast_stage, latest_stage):
    os.chmod(artifact, 0o644)
    tmp_dest = feed_out / f".{artifact.name}.tmp.{os.getpid()}"
    tmp_dest.write_bytes(artifact.read_bytes())
    os.chmod(tmp_dest, 0o644)
    os.replace(tmp_dest, feed_out / artifact.name)

print(f"[INFO]  macOS feed artifacts ready: {zip_path.name} (sha256={digest}), appcast.xml, latest.json")
PY
fi

# ----------------------------
# 8. iOS TestFlight channel
# ----------------------------
if [[ "$WANT_IOS" -eq 1 ]]; then
  info "Verifying LetterRoost iOS Release build settings"
  IOS_SETTINGS_JSON="${WORK_DIR}/ios-settings.json"
  xcodebuild -showBuildSettings -json \
    -project "$PROJECT_PATH" \
    -scheme LetterRoost \
    -configuration Release \
    -destination 'generic/platform=iOS' \
    -derivedDataPath "${WORK_DIR}/DerivedData-iOS" \
    -disableAutomaticPackageResolution \
    > "$IOS_SETTINGS_JSON"

  python3 - "$IOS_SETTINGS_JSON" "$BUNDLE_ID" "$APPLE_TEAM_ID" "$VERSION" "$BUILD_NUMBER" \
    "$IOS_DISTRIBUTION_SHA1" "$IOS_PROFILE_NAME" <<'PY'
import json
from pathlib import Path
import sys

settings_path, bundle_id, team_id, version, build_number, cert_sha1, profile_name = sys.argv[1:8]
entries = json.loads(Path(settings_path).read_text(encoding="utf-8"))
matches = [e["buildSettings"] for e in entries if e.get("target") == "LetterRoost"]
if len(matches) != 1:
    sys.exit(f"Expected 1 LetterRoost target in build settings, found {len(matches)}")
bs = matches[0]
checks = {
    "CONFIGURATION": "Release",
    "PLATFORM_NAME": "iphoneos",
    "PRODUCT_BUNDLE_IDENTIFIER": bundle_id,
    "DEVELOPMENT_TEAM": team_id,
    "CODE_SIGN_STYLE": "Manual",
    "CODE_SIGNING_ALLOWED": "YES",
    "CODE_SIGN_IDENTITY": cert_sha1,
    "PROVISIONING_PROFILE_SPECIFIER": profile_name,
    "MARKETING_VERSION": version,
    "CURRENT_PROJECT_VERSION": build_number,
}
for k, v in checks.items():
    if bs.get(k) != v:
        sys.exit(f"LetterRoost Release setting {k} mismatch: expected '{v}', got '{bs.get(k)}'")
PY

  EXPORT_OPTIONS_PLIST="${WORK_DIR}/ExportOptions.plist"
  python3 - "$EXPORT_OPTIONS_PLIST" "$APPLE_TEAM_ID" "$IOS_DISTRIBUTION_SHA1" "$BUNDLE_ID" "$IOS_PROFILE_NAME" <<'PY'
from pathlib import Path
import plistlib
import sys

out_path, team_id, cert_sha1, bundle_id, profile_name = sys.argv[1:6]
options = {
    "method": "app-store-connect",
    "signingStyle": "manual",
    "destination": "export",
    "manageAppVersionAndBuildNumber": False,
    "teamID": team_id,
    "signingCertificate": cert_sha1,
    "provisioningProfiles": {
        bundle_id: profile_name,
    },
}
Path(out_path).write_bytes(plistlib.dumps(options))
PY

  IOS_ARCHIVE="${WORK_DIR}/LetterRoost.xcarchive"
  info "Archiving LetterRoost (Release, generic/platform=iOS)"
  xcodebuild archive -jobs 2 \
    -project "$PROJECT_PATH" \
    -scheme LetterRoost \
    -configuration Release \
    -destination 'generic/platform=iOS' \
    -derivedDataPath "${WORK_DIR}/DerivedData-iOS" \
    -disableAutomaticPackageResolution \
    -archivePath "$IOS_ARCHIVE"

  IOS_EXPORT_DIR="${WORK_DIR}/ipa"
  info "Exporting signed IPA via xcodebuild -exportArchive"
  xcodebuild -exportArchive \
    -archivePath "$IOS_ARCHIVE" \
    -exportPath "$IOS_EXPORT_DIR" \
    -exportOptionsPlist "$EXPORT_OPTIONS_PLIST"

  IPA_PATH="${IOS_EXPORT_DIR}/LetterRoost.ipa"
  [[ -f "$IPA_PATH" ]] || die "Exported IPA not found at ${IPA_PATH}"

  info "Verifying exported IPA signature, entitlements, Info.plist, and embedded profile"
  python3 - "$IPA_PATH" "$BUNDLE_ID" "$APPLE_TEAM_ID" "$VERSION" "$BUILD_NUMBER" \
    "$IOS_DISTRIBUTION_SHA1" "$IOS_MAIN_PROFILE_UUID" "$WORK_DIR" <<'PY'
import hashlib
from pathlib import Path
import plistlib
import stat
import subprocess
import sys
import tempfile
import zipfile

ipa = Path(sys.argv[1])
bundle_id, team_id, version, build_number, cert_sha1, profile_uuid, work_dir = sys.argv[2:9]

def run(*args):
    proc = subprocess.run(args, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if proc.returncode != 0:
        sys.exit(f"{args[0]} failed: {proc.stderr.decode(errors='replace').strip()}")
    return proc

with zipfile.ZipFile(ipa) as zf:
    seen = set()
    for item in zf.infolist():
        name = item.filename.rstrip("/")
        if (
            name in seen
            or any(part in ("", ".", "..") for part in name.split("/"))
            or "\\" in name
            or stat.S_ISLNK(item.external_attr >> 16)
        ):
            sys.exit(f"IPA contains unsafe ZIP entry: {item.filename}")
        seen.add(name)

with tempfile.TemporaryDirectory(dir=work_dir, prefix="verify-ipa-") as tmp:
    unpack = Path(tmp) / "unpacked"
    run("ditto", "-x", "-k", str(ipa), str(unpack))
    apps = list((unpack / "Payload").glob("*.app"))
    app = unpack / "Payload/LetterRoost.app"
    if apps != [app]:
        sys.exit(f"Unexpected IPA Payload app bundles: {apps}")

    info = plistlib.loads((app / "Info.plist").read_bytes())
    expected_info = {
        "CFBundleIdentifier": bundle_id,
        "CFBundleShortVersionString": version,
        "CFBundleVersion": build_number,
    }
    for k, v in expected_info.items():
        if str(info.get(k, "")) != v:
            sys.exit(f"iOS Info.plist mismatch for {k}: expected '{v}', got '{info.get(k)}'")
    if info.get("ITSAppUsesNonExemptEncryption") is not False:
        sys.exit("iOS Info.plist must set ITSAppUsesNonExemptEncryption=false")

    run("codesign", "--verify", "--deep", "--strict", "-R=anchor apple generic", str(app))
    sig_lines = run("codesign", "--display", "--verbose=4", str(app)).stderr.decode(errors="replace").splitlines()
    if f"Identifier={bundle_id}" not in sig_lines or f"TeamIdentifier={team_id}" not in sig_lines:
        sys.exit("iOS IPA codesign Identifier or TeamIdentifier mismatch")
    if not any(line.startswith("Authority=Apple Distribution: ") for line in sig_lines):
        sys.exit("iOS IPA not signed with Apple Distribution certificate")

    cert_prefix = Path(tmp) / "cert-"
    run("codesign", "--display", f"--extract-certificates={cert_prefix}", str(app))
    leaf_sha1 = hashlib.sha1((Path(tmp) / "cert-0").read_bytes()).hexdigest().upper()
    if leaf_sha1 != cert_sha1:
        sys.exit(f"iOS IPA leaf certificate SHA-1 mismatch (expected {cert_sha1}, got {leaf_sha1})")

    ent = plistlib.loads(run("codesign", "--display", "--entitlements", "-", "--xml", str(app)).stdout)
    if ent.get("get-task-allow") is not False:
        sys.exit("iOS IPA must have get-task-allow=false")
    if ent.get("beta-reports-active") is not True:
        sys.exit("iOS IPA must have beta-reports-active=true")
    if "com.apple.security.application-groups" in ent:
        sys.exit("iOS IPA must not contain com.apple.security.application-groups")

    profile = plistlib.loads(run("security", "cms", "-D", "-i", str(app / "embedded.mobileprovision")).stdout)
    if str(profile.get("UUID", "")).upper() != profile_uuid:
        sys.exit("Embedded mobileprovision UUID mismatch")

digest = hashlib.sha256(ipa.read_bytes()).hexdigest()
print(f"[INFO]  iOS IPA verified (sha256={digest}, bytes={ipa.stat().st_size})")
PY

  info "Uploading iOS IPA to App Store Connect via xcrun altool"
  API_PRIVATE_KEYS_DIR="$(dirname "$ASC_API_KEY_PATH")" \
    xcrun altool --upload-app \
    -f "$IPA_PATH" \
    -t ios \
    --apiKey "$ASC_API_KEY_ID" \
    --apiIssuer "$ASC_API_ISSUER_ID"

  info "Updating feed-out/latest.json with iOS TestFlight metadata"
  python3 - "$FEED_OUT_DIR" "$VERSION" "$BUILD_NUMBER" "$RELEASE_NOTES" "$IOS_MIN_OS" "$TESTFLIGHT_URL" <<'PY'
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import sys

feed_out_str, version, build_number, notes, min_os, testflight_url = sys.argv[1:7]
feed_out = Path(feed_out_str)
latest_path = feed_out / "latest.json"

if latest_path.exists():
    raw_latest = latest_path.read_bytes()
    if not raw_latest:
        sys.exit("Existing latest.json is empty")
    manifest = json.loads(raw_latest)
    if not isinstance(manifest, dict) or manifest.get("schema_version") != 1:
        sys.exit("Existing latest.json has invalid schema")
else:
    manifest = {"schema_version": 1}

now = datetime.now(timezone.utc).replace(microsecond=0)
timestamp = now.isoformat().replace("+00:00", "Z")
manifest["ios"] = {
    "version": version,
    "build": build_number,
    "notes": notes,
    "published_at": timestamp,
    "min_os": min_os,
    "testflight_url": testflight_url,
}
manifest["updated_at"] = timestamp

tmp_dest = feed_out / f".latest.json.tmp.{os.getpid()}"
tmp_dest.write_text(json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
os.chmod(tmp_dest, 0o644)
os.replace(tmp_dest, latest_path)
print(f"[INFO]  iOS feed metadata updated in {latest_path}")
PY
fi

info "LetterRoost Apple release completed cleanly (channel=${CHANNEL}, version=${VERSION}, build=${BUILD_NUMBER})"
