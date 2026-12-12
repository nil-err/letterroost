"""Build a deterministic archive from explicit, reviewed source paths only."""
import io
import tarfile
import gzip
from pathlib import Path

root = Path(__file__).resolve().parents[1]
paths = (root / "SOURCE_FILES").read_text(encoding="utf-8").splitlines()
if paths != sorted(set(paths)) or "SOURCE_FILES" not in paths:
    raise ValueError("check SOURCE_FILES order and membership")

with (root / "web/dist/source.tar.gz").open("xb") as dest:
    with gzip.GzipFile(filename="", mode="wb", fileobj=dest, mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w|", format=tarfile.USTAR_FORMAT) as tar:
            for name in paths:
                path = root / name
                if (path.resolve() != path or not path.is_relative_to(root)
                        or not path.is_file() or name != path.relative_to(root).as_posix()
                        or any(p in {".git", "node_modules"} for p in path.parts)
                        or (name.startswith("web/dist/") and name != "web/dist/.gitkeep")):
                    raise ValueError(f"invalid source path {name!r}")
                data = path.read_bytes()
                entry = tarfile.TarInfo("letterroost/" + name)
                entry.size = len(data)
                entry.mode = 0o755 if path.stat().st_mode & 0o111 else 0o644
                tar.addfile(entry, io.BytesIO(data))
