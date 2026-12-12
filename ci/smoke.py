"""Exercise the actual OCI layers in a disposable network namespace."""

import base64
import gzip
import hashlib
import io
import json
import os
import shutil
import subprocess as sp
import sys
import tarfile
import tempfile
import time
import urllib.request
from pathlib import Path

if not __debug__:
    raise RuntimeError("checks require Python without -O")
layout, version, rev = sys.argv[1:]
layout = Path(layout)


def blob(desc):
    data = (layout / "blobs/sha256" / desc["digest"][7:]).read_bytes()
    assert (
        len(data) == desc["size"]
        and "sha256:" + hashlib.sha256(data).hexdigest() == desc["digest"]
    )
    return data


sp.run(["ip", "link", "set", "lo", "up"], check=True)
(index,) = json.loads((layout / "index.json").read_bytes())["manifests"]
images = json.loads(blob(index))["manifests"]
assert [m["platform"] for m in images] == [
    {"os": "linux", "architecture": a} for a in ("amd64", "arm64")
]
source = Path("web/dist/source.tar.gz").read_bytes()
for image in images:
    arch = image["platform"]["architecture"]
    manifest = json.loads(blob(image))
    config = json.loads(blob(manifest["config"]))
    assert config["architecture"] == arch and config["os"] == "linux"
    cfg = config["config"]
    assert cfg["User"] == "1000:1000" and cfg["WorkingDir"] == "/data"
    (layer,) = manifest["layers"]
    content = gzip.decompress(blob(layer))
    assert config["rootfs"]["diff_ids"] == [
        "sha256:" + hashlib.sha256(content).hexdigest()
    ]
    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        root.chmod(0o755)
        with tarfile.open(fileobj=io.BytesIO(content)) as tar:
            assert all(
                (x.isfile() or x.isdir())
                and not x.name.startswith("/")
                and ".." not in Path(x.name).parts
                for x in tar
            )
            directory = tar.getmember("data")
            assert (directory.uid, directory.gid, directory.mode) == (1000, 1000, 0o700)
            # A rootless unshare -Urn test can only store one UID on disk.
            # Remap it back to 1000 inside the nested chroot below.
            mapped = Path("/proc/self/uid_map").read_text().split()[-1] == "1"
            if mapped:
                for entry in tar:
                    entry.uid = entry.gid = 0
            tar.extractall(root, numeric_owner=True)
        binary = root / "usr/local/bin"
        assert (binary / "source.tar.gz").read_bytes() == source
        for path in ("LICENSE", "GO-NOTICES.txt", "web/public/WEB-NOTICES.txt"):
            assert (binary / Path(path).name).read_bytes() == Path(path).read_bytes()
        cmd = ["chroot", "--userspec=1000:1000", tmp]
        if mapped:
            cmd = [
                "unshare",
                "--user",
                "--map-user=1000",
                "--map-group=1000",
                "--keep-caps",
                "chroot",
                tmp,
            ]
        if arch == "arm64":
            shutil.copy(shutil.which("qemu-aarch64-static"), root / "qemu")
            cmd += ["/qemu"]
        cmd += cfg["Entrypoint"]
        env = dict(x.split("=", 1) for x in cfg["Env"])
        env["PATH"] = "/usr/sbin:/usr/bin:/usr/local/bin"
        v = sp.check_output(cmd + ["version"], env=env, text=True)
        assert f"mailhub {version} (commit={rev}," in v and f"linux/{arch}" in v
        env.update(
            MAILHUB_MASTER_KEY=base64.b64encode(os.urandom(32)).decode(),
            MAILHUB_ADMIN_PASSWORD_HASH=sp.check_output(
                cmd + ["hash-password"],
                input=os.urandom(20).hex().encode() + b"\n",
                env=env,
            )
            .decode()
            .strip(),
        )
        proc = sp.Popen(cmd + cfg["Cmd"], env=env, stdout=sp.DEVNULL)
        try:
            for _ in range(300):
                assert proc.poll() is None
                try:
                    with urllib.request.urlopen(
                        "http://127.0.0.1:8080/health", timeout=1
                    ) as r:
                        assert r.status == 200
                    break
                except OSError:
                    time.sleep(0.1)
            else:
                raise TimeoutError(arch)
            sp.run(cmd + ["healthcheck"], env=env, check=True, timeout=30)
            for path in ["/", "/source.tar.gz"]:
                with urllib.request.urlopen(
                    "http://127.0.0.1:8080" + path, timeout=10
                ) as r:
                    b = r.read()
                    assert r.status == 200 and b and (path == "/" or b == source)
            db = (root / "data/db/mailhub.sqlite").stat()
            assert db.st_size and db.st_uid == (0 if mapped else 1000)
            print(v.strip(), "OK", flush=True)
        finally:
            if proc.poll() is None:
                proc.terminate()
            proc.wait(timeout=10)
