#!/usr/bin/env python3
"""Generate the document icons for the file types Brick opens.

A Brick package syncs as a small pointer file (see
internal/syncengine/pointer.go), and the installers register those files'
extensions with the app so a double-click opens the document in the browser.
This script draws each type's icon: its logo from src/ on a white square
with 10% rounded corners, as the Webbite Write app icon is drawn. It writes,
next to itself:

  <name>.svg   the icon (Linux's scalable mimetype icon)
  <name>.png   256x256 (Linux's fallback size, and the MSIX logo's source)
  <name>.icns  macOS (copied into the bundle's Resources)
  <name>.ico   Windows (installed next to brick-ui.exe)

The outputs are checked in, so building the app needs none of this. Run it
again after changing a logo or adding a type:

  python3 build/filetypes/generate.py

Needs Inkscape (to render the SVGs) and Pillow.
"""

import io
import os
import subprocess
import sys
import tempfile
import xml.etree.ElementTree as ET

from PIL import Image

HERE = os.path.dirname(os.path.abspath(__file__))
SVG_NS = "http://www.w3.org/2000/svg"

SIZE = 512
RADIUS = SIZE * 0.10
# Each file type: output name, its logo, and the share of the icon the
# logo's viewBox takes, centred. Both are sized so the drawing itself (the
# viewBox has margins around it) spans 69% of the icon's width, as in Webbite
# Write's own icon (write-hq/public/icons/icon-512.png).
TYPES = [
    ("wdoc", "src/write-logo.svg", 0.768),  # Webbite Write documents (.wdoc)
    ("webbite", "src/webbite-logo.svg", 0.725),  # any other kind (.webbite)
]

ICNS_SIZES = [16, 32, 64, 128, 256, 512, 1024]
ICO_SIZES = [16, 24, 32, 48, 64, 128, 256]


def compose(logo_path, box):
    """The icon's SVG: the logo, nested by its own viewBox, on the square."""
    ET.register_namespace("", SVG_NS)
    src = ET.parse(os.path.join(HERE, logo_path)).getroot()
    view_box = src.get("viewBox")
    box *= SIZE
    off = (SIZE - box) / 2
    root = ET.Element(
        f"{{{SVG_NS}}}svg",
        {"width": str(SIZE), "height": str(SIZE), "viewBox": f"0 0 {SIZE} {SIZE}"},
    )
    ET.SubElement(
        root,
        f"{{{SVG_NS}}}rect",
        {"width": str(SIZE), "height": str(SIZE), "rx": f"{RADIUS:g}", "fill": "#ffffff"},
    )
    logo = ET.SubElement(
        root,
        f"{{{SVG_NS}}}svg",
        {"x": f"{off:g}", "y": f"{off:g}", "width": f"{box:g}", "height": f"{box:g}", "viewBox": view_box},
    )
    for child in src:
        tag = child.tag.split("}")[-1]
        if tag in ("defs", "metadata", "namedview") and len(child) == 0:
            continue
        logo.append(child)
    ET.indent(root)
    return ET.tostring(root, encoding="unicode") + "\n"


def render(svg_path, size):
    with tempfile.NamedTemporaryFile(suffix=".png") as out:
        subprocess.run(
            ["inkscape", svg_path, "--export-type=png", f"--export-filename={out.name}",
             f"--export-width={size}", f"--export-height={size}"],
            check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        return Image.open(io.BytesIO(open(out.name, "rb").read())).convert("RGBA")


def main():
    for name, logo, box in TYPES:
        svg_path = os.path.join(HERE, name + ".svg")
        with open(svg_path, "w") as f:
            f.write(compose(logo, box))
        # Each size rendered from the SVG rather than scaled down from the
        # largest, so the small ones stay crisp.
        images = {s: render(svg_path, s) for s in sorted(set(ICNS_SIZES + ICO_SIZES))}
        images[256].save(os.path.join(HERE, name + ".png"))
        images[1024].save(
            os.path.join(HERE, name + ".icns"),
            append_images=[images[s] for s in ICNS_SIZES if s != 1024],
        )
        images[256].save(
            os.path.join(HERE, name + ".ico"),
            sizes=[(s, s) for s in ICO_SIZES],
            append_images=[images[s] for s in ICO_SIZES if s != 256],
        )
        print(f"{name}: {name}.svg {name}.png {name}.icns {name}.ico")


if __name__ == "__main__":
    sys.exit(main())
