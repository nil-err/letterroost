import gzip
import hashlib
import io
import json
import ssl
import subprocess as sp
import sys
import tarfile
import zipfile
from pathlib import Path as P

if not __debug__:
    raise RuntimeError("checks require Python without -O")
version, rev = sys.argv[2:]
# Check the release archive against every indexed blob, including executable modes.
entries = {}
for row in (
    sp.check_output(["git", "ls-files", "--stage", "-z"]).decode().split("\0")[:-1]
):
    spec, name = row.split("\t", 1)
    mode, oid, stage = spec.split()
    assert mode in ("100644", "100755") and stage == "0"
    entries["letterroost/" + name] = (int(mode, 8) & 0o777, oid)
with tarfile.open("web/dist/source.tar.gz") as archive:
    assert archive.getnames() == sorted(entries)
    for item in archive:
        assert item.isfile()
        body = archive.extractfile(item).read()
        oid = hashlib.sha1(b"blob %d\0" % len(body) + body).hexdigest()
        assert entries[item.name] == (item.mode, oid), item.name
print("verified source files:", len(entries))

o = P(sys.argv[1])
oci = o / "oci"
blobs = oci / "blobs/sha256"
blobs.mkdir(parents=True, exist_ok=True)


def sha(b):
    return hashlib.sha256(b).hexdigest()


def j(x):
    return json.dumps(x, sort_keys=True, separators=(",", ":")).encode()


def gz(b):
    return gzip.compress(b, compresslevel=6, mtime=0)


def tar(files, dirs=False):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w", format=tarfile.USTAR_FORMAT) as t:
        if dirs:
            for d in sorted(
                {"data", "tmp"}
                | {str(d) for k in files for d in P(k).parents if str(d) != "."}
            ):
                i = tarfile.TarInfo(d)
                i.type = tarfile.DIRTYPE
                i.mode = 0o700 if d == "data" else 0o1777 if d == "tmp" else 0o755
                if d == "data":
                    i.uid = i.gid = 1000
                t.addfile(i)
        for k, b in sorted(files.items()):
            i = tarfile.TarInfo(k)
            i.size = len(b)
            i.mode = 0o755 if k == "usr/local/bin/mailhub" else 0o644
            t.addfile(i, io.BytesIO(b))
    return buf.getvalue()


mt = "application/vnd.oci.image."


def blob(b, kind):
    (blobs / sha(b)).write_bytes(b)
    return {"mediaType": mt + kind, "digest": "sha256:" + sha(b), "size": len(b)}


roots = []
for row in sorted(
    P("/var/lib/dpkg/info/ca-certificates.md5sums").read_text().splitlines()
):
    md, k = row.split(maxsplit=1)
    if P(k).parent != P("usr/share/ca-certificates/mozilla") or not k.endswith(".crt"):
        continue
    p = P("/") / k
    b = p.read_bytes()
    assert not p.is_symlink() and hashlib.md5(b).hexdigest() == md
    roots.append(
        ssl.DER_cert_to_PEM_cert(ssl.PEM_cert_to_DER_cert(b.decode())).encode()
    )
assert len(set(roots)) == len(roots) > 100
cert = b"".join(sorted(roots))
z = (
    P(sp.check_output(["go", "env", "GOROOT"], text=True).strip())
    / "lib/time/zoneinfo.zip"
).read_bytes()
assert "Asia/Shanghai" in zipfile.ZipFile(io.BytesIO(z)).namelist()
print("ca", sha(cert), "tz", sha(z))
src = P(".")
files = {"etc/ssl/certs/ca-certificates.crt": cert, "usr/share/zoneinfo.zip": z}
doc = "usr/local/bin/"
for k in [
    "LICENSE",
    "GO-NOTICES.txt",
    "web/public/WEB-NOTICES.txt",
    "web/dist/source.tar.gz",
    "internal/clientapi/reset-after-restore.sql",
]:
    files[doc + (k if k.startswith("internal/") else P(k).name)] = (
        src / k
    ).read_bytes()
for k in ["doc/ca-certificates/copyright", "common-licenses/MPL-2.0"]:
    files["usr/share/" + k] = P("/usr/share", k).read_bytes()
ca_version = sp.check_output(
    ["dpkg-query", "-W", "-f=${Version}", "ca-certificates"], text=True
)
files["usr/share/doc/ca-certificates/source.txt"] = (
    f"Mozilla Contributors, ca-certificates {ca_version}, Mozilla PEM roots only.\nhttps://launchpad.net/ubuntu/+source/ca-certificates/{ca_version}\n".encode()
)
labels = {
    "org.opencontainers.image." + k: v
    for k, v in {
        "source": "https://github.com/nil-err/letterroost",
        "revision": rev,
        "version": version,
        "title": "LetterRoost",
        "licenses": "AGPL-3.0-only",
    }.items()
}
idx = []
for a in ["amd64", "arm64"]:
    binary = (o / ("mailhub-" + a)).read_bytes()
    assert files[doc + "source.tar.gz"] in binary and rev.encode() in binary
    files[doc + "mailhub"] = binary
    layer = tar(files, True)
    diff = sha(layer)
    cfg = j(
        {
            "architecture": a,
            "os": "linux",
            "config": {
                "User": "1000:1000",
                "Env": [
                    "PATH=/usr/local/bin",
                    "MAILHUB_DATA_DIR=/data",
                    "MAILHUB_LISTEN_ADDR=0.0.0.0:8080",
                    "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
                    "ZONEINFO=/usr/share/zoneinfo.zip",
                ],
                "WorkingDir": "/data",
                "Entrypoint": ["/usr/local/bin/mailhub"],
                "Cmd": ["serve"],
                "ExposedPorts": {"8080/tcp": {}},
                "Labels": labels,
            },
            "rootfs": {"type": "layers", "diff_ids": ["sha256:" + diff]},
            "history": [{"created_by": "LetterRoost " + version}],
        }
    )
    man = j(
        {
            "schemaVersion": 2,
            "mediaType": mt + "manifest.v1+json",
            "config": blob(cfg, "config.v1+json"),
            "layers": [blob(gz(layer), "layer.v1.tar+gzip")],
        }
    )
    desc = blob(man, "manifest.v1+json")
    idx.append(dict(**desc, platform={"architecture": a, "os": "linux"}))
    print(a, desc["digest"])

index = blob(
    j({"schemaVersion": 2, "mediaType": mt + "index.v1+json", "manifests": idx}),
    "index.v1+json",
)
index["annotations"] = {"org.opencontainers.image.ref.name": "candidate"}
(oci / "index.json").write_bytes(j({"schemaVersion": 2, "manifests": [index]}))
(oci / "oci-layout").write_bytes(j({"imageLayoutVersion": "1.0.0"}))
print("index", index["digest"])
