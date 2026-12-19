#!/usr/bin/env python3
"""Record the Trellis demo GIF from real command output.

The script builds the real `trellis` binary, runs it in a temporary
TRELLIS_HOME with the built-in offline mock provider and a recorded script,
captures stdout/stderr verbatim, and renders the transcript into an animated
terminal GIF.

Requires Python 3.9+ and Pillow (`pip install pillow`).

Usage:
    python3 scripts/record-demo.py [--out docs/demo.gif] [--font-size 15]

The raw captured transcript is written next to the GIF as demo.txt.
"""

import argparse
import json
import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

try:
    from PIL import Image, ImageDraw, ImageFont
except ImportError:  # pragma: no cover
    sys.stderr.write("Pillow is required: pip install pillow\n")
    raise SystemExit(1)

ROOT = Path(__file__).resolve().parent.parent

BG = (13, 17, 23)
TITLE_BG = (22, 27, 34)
BORDER = (48, 54, 61)
TEXT = (201, 209, 217)
DIM = (139, 148, 158)
BLUE = (88, 166, 255)
GREEN = (126, 231, 135)
PURPLE = (210, 168, 255)
YELLOW = (240, 136, 66)
WHITE = (240, 246, 252)

SCRIPT = {
    "scenarios": [
        {
            "name": "second-run",
            "match": "release notes again",
            "steps": [
                {
                    "tool_calls": [
                        {
                            "name": "write_file",
                            "arguments": {
                                "path": "NOTES.md",
                                "content": "# Release 1.3\n\n- Skill reuse demo\n",
                            },
                        }
                    ]
                },
                {"text": "Wrote NOTES.md with the saved release-notes skill."},
            ],
        },
        {
            "name": "first-run",
            "match": "release notes for v1.2",
            "steps": [
                {
                    "tool_calls": [
                        {
                            "name": "write_file",
                            "arguments": {
                                "path": "RELEASE.md",
                                "content": "# Release 1.2\n\n- Faster session search\n- Safer shell approvals\n",
                            },
                        }
                    ]
                },
                {"text": "Created RELEASE.md with the release notes for v1.2."},
            ],
            "skill": (
                "---\n"
                "name: release-notes\n"
                "description: Write short release notes from a list of changes\n"
                "keywords: release, notes, changelog\n"
                "version: 1\n"
                "---\n\n"
                "# Steps\n"
                "1. Ask for the version and the list of changes.\n"
                "2. Write a Markdown file with one bullet per change.\n"
                "3. Put the version in the title.\n"
            ),
        },
    ]
}


def build_binary(workdir: Path) -> Path:
    override = os.environ.get("TRELLIS_BIN")
    if override:
        return Path(override).resolve()
    out = workdir / "trellis"
    # The system Go builds the demo binary. On macOS 26, Go 1.22 binaries lack
    # LC_UUID and dyld aborts them; use Go 1.24 or newer there.
    subprocess.run(
        ["go", "build", "-o", str(out), "./cmd/trellis"],
        cwd=ROOT,
        check=True,
    )
    return out


def read_frames(path: Path, width: int) -> list[tuple[str, tuple]]:
    """Turn the transcript into (text, color) rows, wrapped to the terminal."""
    import textwrap

    rows: list[tuple[str, tuple]] = []
    for raw in path.read_text().splitlines():
        if raw.startswith("$ "):
            color = BLUE
        elif raw.startswith("[skill]") or raw.startswith("  Accept") or raw.startswith("  Drafted") or raw.startswith("  keywords") or raw.startswith("  Write"):
            color = PURPLE
        elif raw.startswith("[trellis]"):
            color = YELLOW
        elif raw.startswith("["):
            color = GREEN
        elif raw.startswith("    "):
            color = DIM
        else:
            color = TEXT
        # Rough character budget for the chosen font and window width.
        budget = max(40, int(width / 8.6))
        for chunk in raw.split("\n"):
            if not chunk:
                rows.append(("", color))
                continue
            wrapped = textwrap.wrap(chunk, budget, subsequent_indent="    ", drop_whitespace=False) or [""]
            for piece in wrapped:
                rows.append((piece, color))
    return rows


def render(rows, upto, width, height, font, mono, title_font):
    img = Image.new("RGB", (width, height), BG)
    d = ImageDraw.Draw(img)
    # Title bar
    d.rectangle([0, 0, width, 34], fill=TITLE_BG)
    d.line([0, 34, width, 34], fill=BORDER)
    for i, c in enumerate([(255, 95, 86), (255, 189, 46), (39, 201, 63)]):
        d.ellipse([14 + i * 20, 11, 26 + i * 20, 23], fill=c)
    d.text((82, 8), "trellis - offline demo (mock provider)", font=title_font, fill=DIM)
    # Body
    y = 46
    line_height = font.size + 7
    for text, color in rows[:upto]:
        d.text((22, y), text, font=mono if color in (GREEN, DIM) else font, fill=color)
        y += line_height
    return img


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", default=str(ROOT / "docs" / "demo.gif"))
    ap.add_argument("--font-size", type=int, default=15)
    ap.add_argument("--width", type=int, default=900)
    args = ap.parse_args()

    out_path = Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    txt_path = out_path.with_suffix(".txt")

    work = Path(tempfile.mkdtemp(prefix="trellis-demo-"))
    home = work / "home"
    ws = work / "work"
    home.mkdir()
    ws.mkdir()
    try:
        binary = build_binary(work)
        cfg = {
            "provider": "mock",
            "model": "mock-1",
            "workspace": str(ws),
            "mock_script": "script.json",
            "approval": {"default": "allow"},
            "learning": {"enabled": True, "min_steps": 1, "auto_accept": False},
            "memory": {"enabled": False},
            "cron": {"missed": "skip"},
        }
        (home / "config.json").write_text(json.dumps(cfg, indent=2))
        (home / "script.json").write_text(json.dumps(SCRIPT, indent=2))
        env = dict(os.environ)
        env["TRELLIS_HOME"] = str(home)

        commands = [
            ["run", "--session", "demo", "Create release notes for v1.2 in RELEASE.md"],
            ["skills", "accept", "release-notes"],
            ["run", "--session", "reuse", "Prepare release notes again in NOTES.md"],
            ["skills", "list"],
        ]
        transcript = []
        for argv in commands:
            shown = "trellis " + " ".join(
                f'"{a}"' if " " in a else a for a in argv
            )
            transcript.append("$ " + shown)
            proc = subprocess.run(
                [str(binary)] + argv,
                cwd=str(work),
                env=env,
                stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT,
                text=True,
                check=False,
            )
            if proc.returncode != 0:
                sys.stderr.write(f"command failed ({proc.returncode}): {shown}\n{proc.stdout}\n")
                return 1
            lines = proc.stdout.rstrip("\n").split("\n")
            transcript.extend(lines)
            transcript.append("")
        txt_path.write_text("\n".join(transcript).rstrip() + "\n")

        # Fonts: Pillow's bundled scalable font needs Pillow 10.1 or newer.
        try:
            font = ImageFont.load_default(size=args.font_size)
            mono = ImageFont.load_default(size=args.font_size)
            title_font = ImageFont.load_default(size=12)
        except TypeError:
            sys.stderr.write("Pillow 10.1 or newer is required for scalable fonts: pip install -U pillow\n")
            return 1
        try:
            font = ImageFont.truetype("DejaVuSansMono.ttf", args.font_size)
            mono = font
            title_font = ImageFont.truetype("DejaVuSansMono.ttf", 12)
        except OSError:
            pass

        rows = read_frames(txt_path, args.width)
        line_height = args.font_size + 7
        height = 46 + len(rows) * line_height + 16
        # Keep the GIF a reasonable size if the transcript grows.
        max_height = 900
        if height > max_height:
            height = max_height
            rows = rows[: (max_height - 60) // line_height]

        frames: list[Image.Image] = []
        durations: list[int] = []

        # Type each command quickly, then reveal its output a couple of lines
        # at a time. The raw line list drives the animation.
        i = 0
        while i < len(rows):
            text, color = rows[i]
            if text.startswith("$ "):
                for end in range(6, len(text) + 6, 6):
                    partial = rows[:i] + [(text[: min(end, len(text))], color)]
                    frames.append(render(partial, len(partial), args.width, height, font, mono, title_font))
                    durations.append(45)
                i += 1
                # Reveal output lines in pairs.
                reveal = 0
                while i < len(rows) and not rows[i][0].startswith("$ "):
                    reveal += 2
                    idx = min(len(rows), i + reveal)
                    frames.append(render(rows, idx, args.width, height, font, mono, title_font))
                    durations.append(420)
                    i = idx
            else:
                i += 1
        final = render(rows, len(rows), args.width, height, font, mono, title_font)
        frames.append(final)
        durations.append(4500)
        # Hold the final frame a little longer and save.
        pal_frames = [f.convert("P", palette=Image.ADAPTIVE, colors=32) for f in frames]
        pal_frames[0].save(
            out_path,
            save_all=True,
            append_images=pal_frames[1:],
            duration=durations,
            loop=0,
            optimize=True,
            disposal=1,
        )
        print(f"wrote {out_path} ({out_path.stat().st_size // 1024} KiB, {len(frames)} frames)")
        print(f"wrote {txt_path}")
        return 0
    finally:
        shutil.rmtree(work, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
