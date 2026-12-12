#!/bin/sh
set -eu
umask 077
here=$(cd "$(dirname "$0")" && pwd)
export CLIENT_SCRIPT="$here/run.py"
: "${TMPDIR:?set a private task directory}"
fixture=$(mktemp -d "$TMPDIR/pilot.XXXXXXXX")
source_dir=${1:?synthetic pilot module directory}
cd -P "$source_dir"
export XDG_CONFIG_HOME="$fixture/config" GOENV=off GOWORK=off
mkdir -p "$XDG_CONFIG_HOME/go/telemetry"
printf off > "$XDG_CONFIG_HOME/go/telemetry/mode"
test ! -e internal/httpapi/independent_client_test.go
python3 - "$here" "$fixture" <<'PYTHON'
import json
import re
from pathlib import Path
import sys

test = Path.cwd() / "internal/httpapi/independent_client_test.go"
source = Path(sys.argv[1]) / "walkthrough_test.go"
fixture = Path(sys.argv[2])
target = Path.cwd() / "cmd/mailhub/independent_personal_test.go"
if target.exists():
    raise SystemExit("personal test path already exists")
module = re.search(r"^module ([a-zA-Z0-9./_-]+)$", Path("go.mod").read_text(), re.M)[1]
personal = fixture / "personal_test.go"
personal.write_text(source.with_name("personal_test.go").read_text().replace(
    "example.org/server/internal/", module + "/internal/"))
(fixture / "overlay.json").write_text(json.dumps({
    "Replace": {str(test): str(source), str(target): str(personal)}}))
PYTHON
export GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOMAXPROCS=2
go test -v -overlay="$fixture/overlay.json" -mod=readonly -p 1 -timeout 30s -count=1 -run '^TestIndependent(Client|Personal)$' ./internal/httpapi ./cmd/mailhub > "$fixture/test.log" 2>&1 || { cat "$fixture/test.log"; exit 1; }
cat "$fixture/test.log"
for test_name in TestIndependentClient TestIndependentPersonal; do
    grep -q "^--- PASS: $test_name " "$fixture/test.log" || {
        echo "Missing test result for $test_name" >&2
        exit 1
    }
done
