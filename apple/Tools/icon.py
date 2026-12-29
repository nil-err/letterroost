"""Render the LetterRoost envelope and nest from geometry. Python 3, no dependencies."""
from pathlib import Path
import struct
import zlib


def pixel(x, y):
    # Folded ivory envelope above two curved nest bands.
    a = abs(x - 512)
    if a <= 312 and 254 <= y <= 646 and max(a-266, 0)**2 + max(abs(y-450)-150, 0)**2 <= 46**2:
        if y < 467 - a * 0.62:
            return 255, 250, 229
        if y < 502 - a * 0.62:
            return 13, 85, 96
        return 255, 203, 103
    if (a < 348 and 710 <= y + a*a/1320 < 767 or
            a < 233 and 816 <= y + a*a/1320 < 859):
        return 255, 250, 229
    t = int((x + y) // 32)
    return 12, 112-t, 117-t//2


def chunk(tag, data):
    return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", zlib.crc32(tag + data))


if __name__ == "__main__":
    rows = bytearray()
    for y in range(1024):
        rows.append(0)
        for x in range(1024):
            colors = [pixel(x+i, y+j) for i in (.25, .75) for j in (.25, .75)]
            rows.extend(sum(channel)//4 for channel in zip(*colors))
    header = struct.pack(">IIBBBBB", 1024, 1024, 8, 2, 0, 0, 0)
    out = Path(__file__).resolve().parents[1] / "Resources/Assets.xcassets/AppIcon.appiconset/AppIcon.png"
    out.write_bytes(b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", header)
                    + chunk(b"IDAT", zlib.compress(rows, 9)) + chunk(b"IEND", b""))
