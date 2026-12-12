"""Exercise the publish step with a synthetic registry and no credentials."""

import hashlib
import json
import os
import subprocess
import sys
import tempfile
import textwrap
import unittest
from pathlib import Path

IMAGE = "ghcr.io/nil-err/letterroost"
OLD, NEW = "0.2.9", "0.2.10"
INDEX = {
    "schemaVersion": 2,
    "mediaType": "application/vnd.oci.image.index.v1+json",
    "manifests": [
        {
            "digest": "sha256:" + digit * 64,
            "platform": {"os": "linux", "architecture": arch},
        }
        for arch, digit in [("amd64", "1"), ("arm64", "2")]
    ],
}


def writes():
    path = Path("writes")
    return path.read_text().splitlines() if path.exists() else []


class Registry:
    """GHCR token and manifest endpoints, loaded by sitecustomize in test children."""

    def __init__(self, host, **kwargs):
        assert host == "ghcr.io"

    def request(self, method, path, headers):
        assert method == "GET"
        self.path = path

    def getresponse(self):
        self.status = 200
        self.body = b'{"token":"fixture"}'
        if self.path.startswith("/token?"):
            return self
        prefix = "/v2/nil-err/letterroost/manifests/"
        assert self.path.startswith(prefix)
        tag = self.path.removeprefix(prefix)
        with Path("reads").open("a") as log:
            print(tag, file=log)
        state = json.loads(os.environ["FIXTURE"])
        value = state["aliases"].get(tag, "missing")
        if value == "timeout":
            raise TimeoutError
        if value == "missing":
            self.status = 404
            self.body = b'{"errors":[{"code":"MANIFEST_UNKNOWN"}]}'
        elif value == "ambiguous":
            self.status = 404
            self.body = b'{"errors":[{"code":"NAME_UNKNOWN"}]}'
        elif value == "bad digest":
            self.body = b"candidate\n"
            self.invalid_digest = True
        elif value == "denied":
            self.status = 403
        elif value == "malformed":
            self.status = 404
            self.body = b"{"
        else:
            self.body = (value + "\n").encode()
        return self

    def read(self):
        return self.body

    def getheader(self, name):
        if getattr(self, "invalid_digest", False):
            return None
        return "sha256:" + hashlib.sha256(self.body).hexdigest()

    def close(self):
        pass


def skopeo(args):
    state = json.loads(os.environ["FIXTURE"])
    fault = state["fault"]
    current = state["current"]
    if args[0] == "login":
        return
    if args[0] == "copy":
        if not writes() and Path("reads").exists():
            Path("before-write").write_bytes(Path("reads").read_bytes())
        with Path("writes").open("a") as log:
            print(args[-1].split(":")[-1], file=log)
        return
    if args[0] == "list-tags":
        if fault == "list unavailable":
            sys.exit(1)
        tags = [
            "latest",
            current,
            state["candidate"],
            "v" + state["candidate"],
            *state["extra"],
        ]
        print(
            json.dumps(
                {"Repository": IMAGE, "Tags": None if fault == "null tags" else tags}
            )
        )
        return
    if args[:2] == ["inspect", "--config"]:
        arch = "amd64" if args[-1].endswith("1") else "arm64"
        label = NEW if fault == "disagreement" and arch == "arm64" else current
        labels = (
            {}
            if fault == "missing label"
            else {"org.opencontainers.image.version": label}
        )
        print(
            json.dumps(
                {"architecture": arch, "os": "linux", "config": {"Labels": labels}}
            )
        )
        return
    if args[:2] != ["inspect", "--raw"]:
        sys.exit(2)
    if args[-1].endswith(":latest") and "latest" not in writes():
        if fault == "not found":
            sys.exit(1)
        if fault == "bad JSON":
            print("{")
            return
        if fault == "changed" and Path("seen").exists():
            print("{}")
            return
        Path("seen").touch()
        print(json.dumps(INDEX))
        return
    tag = args[-1].split(":")[-1]
    if tag in writes() and fault == "readback mismatch":
        print("different")
    else:
        print("candidate")


class Latest(unittest.TestCase):
    def check_publish(
        self,
        candidate,
        current,
        promote=False,
        fault="",
        extra=(),
        aliases=None,
        fail=False,
        expected=None,
    ):
        workflow = Path(".github/workflows/ci.yml").read_text()
        self.assertIn(
            "group: letterroost-ghcr\n      cancel-in-progress: false", workflow
        )
        step = textwrap.dedent(
            workflow.split("      - name: Publish verified index\n")[1].split(
                "        run: |\n"
            )[1]
        )
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fake = root / "skopeo"
            fake.write_text(f"#!{sys.executable}\n" + Path(__file__).read_text())
            fake.chmod(0o700)
            (root / "sitecustomize.py").write_text(
                Path(__file__).read_text()
                + "\nimport http.client\nhttp.client.HTTPSConnection = Registry\n"
            )
            result = subprocess.run(
                ["bash", "-eo", "pipefail", "-c", step],
                check=False,
                cwd=root,
                env={
                    "PATH": directory + ":/usr/bin:/bin",
                    "RUNNER_TEMP": directory,
                    "PYTHONPATH": directory,
                    "GITHUB_ACTOR": "fixture",
                    "GITHUB_REF_NAME": "v" + candidate,
                    "TOKEN": "",
                    "VERSION": candidate,
                    "DIGEST": "sha256:" + hashlib.sha256(b"candidate\n").hexdigest(),
                    "FIXTURE": json.dumps(
                        {
                            "candidate": candidate,
                            "current": current,
                            "fault": fault,
                            "extra": extra,
                            "aliases": aliases or {},
                        }
                    ),
                },
                capture_output=True,
                text=True,
            )
            if expected is None:
                expected = [candidate, "v" + candidate] + (
                    ["latest"] if promote else []
                )
            actual = (
                (root / "writes").read_text().splitlines()
                if (root / "writes").exists()
                else []
            )
            self.assertEqual(actual, expected, result.stderr)
            self.assertEqual(result.returncode != 0, fail, result.stderr)
            if not fail:
                log = root / ("before-write" if actual else "reads")
                self.assertTrue(log.is_file(), "missing preflight reads")
                self.assertEqual(
                    log.read_text().splitlines(), [candidate, "v" + candidate]
                )

    def test_conflicts_before_any_write(self):
        for aliases in (
            {NEW: "old", "v" + NEW: "old"},
            {NEW: "old"},
            {"v" + NEW: "old"},
            {NEW: "candidate", "v" + NEW: "old"},
        ):
            for current in (OLD, NEW):
                with self.subTest(aliases=aliases, current=current):
                    self.check_publish(
                        NEW, current, aliases=aliases, fail=True, expected=[]
                    )

    def test_inconclusive_preflight(self):
        for value in ("timeout", "denied", "ambiguous", "malformed", "bad digest"):
            with self.subTest(value=value):
                self.check_publish(
                    NEW, OLD, aliases={"v" + NEW: value}, fail=True, expected=[]
                )

    def test_fill_missing_alias_only(self):
        for tag, missing in ((NEW, "v" + NEW), ("v" + NEW, NEW)):
            with self.subTest(missing=missing):
                self.check_publish(
                    NEW, NEW, aliases={tag: "candidate"}, expected=[missing]
                )

    def test_readback_failure(self):
        self.check_publish(
            NEW, OLD, fault="readback mismatch", fail=True, expected=[NEW]
        )

    def test_resume_promotion(self):
        self.check_publish(
            NEW,
            OLD,
            aliases={NEW: "candidate", "v" + NEW: "candidate"},
            expected=["latest"],
        )

    def test_numeric_upgrade(self):
        self.check_publish(NEW, OLD, True)

    def test_backfill(self):
        self.check_publish(OLD, NEW)

    def test_same_version_rerun(self):
        self.check_publish(
            NEW, NEW, aliases={NEW: "candidate", "v" + NEW: "candidate"}, expected=[]
        )

    def test_higher_version_already_published(self):
        for tag in (NEW, "v" + NEW):
            with self.subTest(tag=tag):
                self.check_publish(OLD, "0.2.8", extra=[tag])

    def test_unreliable_registry(self):
        for fault in (
            "not found",
            "bad JSON",
            "missing label",
            "disagreement",
            "list unavailable",
            "null tags",
            "changed",
        ):
            with self.subTest(fault=fault):
                self.check_publish(NEW, OLD, fault=fault)
        self.check_publish(NEW, "0.2.09")


if __name__ == "__main__":
    if Path(sys.argv[0]).name == "skopeo":
        skopeo(sys.argv[1:])
    else:
        unittest.main(verbosity=2)
