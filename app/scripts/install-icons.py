#!/usr/bin/env python3
"""Draws the app's install icons (#519): a lowercase b in the theme's accent on its dark background,
written to app/public/install/ as icon-192.png, icon-512.png and apple-touch-icon.png (180). No
dependency but the standard library: the same pixels every run, and the same bytes for the same zlib,
whose compression of identical pixels another version may encode differently, so the committed icons
can be made again: python3 app/scripts/install-icons.py. The glyph sits inside the middle 60%,
the safe zone a maskable icon keeps, so a launcher's mask never cuts it."""

import os
import struct
import zlib

BACKGROUND = (0x0F, 0x11, 0x15)  # --b-bg
ACCENT = (0x7F, 0x9C, 0xFF)  # --b-accent
SAMPLES = 4  # supersampling a side, for smooth edges


def covered(x, y):
    """Whether the point (x, y), each in 0..1 of the icon's side, is inside the b."""
    # THE STEM: a rounded bar on the left, from the ascender to the baseline.
    stem_left, stem_right, top, base = 0.30, 0.40, 0.22, 0.78
    if stem_left <= x <= stem_right and top <= y <= base:
        return True
    # THE BOWL: a ring on the right of the stem, sitting on the baseline.
    cx, cy, outer, inner = 0.52, 0.60, 0.18, 0.09
    d2 = (x - cx) ** 2 + (y - cy) ** 2
    return inner * inner <= d2 <= outer * outer and x >= stem_left


def png(side):
    rows = []
    for py in range(side):
        row = bytearray([0])  # filter: none
        for px in range(side):
            hits = 0
            for sy in range(SAMPLES):
                for sx in range(SAMPLES):
                    if covered((px + (sx + 0.5) / SAMPLES) / side, (py + (sy + 0.5) / SAMPLES) / side):
                        hits += 1
            a = hits / (SAMPLES * SAMPLES)
            row += bytes(round(b + (f - b) * a) for b, f in zip(BACKGROUND, ACCENT))
        rows.append(bytes(row))

    def chunk(kind, data):
        return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data) & 0xFFFFFFFF)

    header = struct.pack(">IIBBBBB", side, side, 8, 2, 0, 0, 0)  # 8-bit RGB
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", header) +
            chunk(b"IDAT", zlib.compress(b"".join(rows), 9)) + chunk(b"IEND", b""))


def main():
    out = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "public", "install")
    os.makedirs(out, exist_ok=True)
    for name, side in (("icon-192.png", 192), ("icon-512.png", 512), ("apple-touch-icon.png", 180)):
        with open(os.path.join(out, name), "wb") as f:
            f.write(png(side))


if __name__ == "__main__":
    main()
