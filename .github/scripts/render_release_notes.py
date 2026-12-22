#!/usr/bin/env python3
"""Render final GitHub Release notes with exact asset sizes and SHA-256 checksums."""

from __future__ import annotations

import argparse
import hashlib
import json
import re
import sys
from pathlib import Path


CHECKSUM_BLOCK_RE = re.compile(
    r"<!--\s*CHECKSUMS_START\s*-->.*?<!--\s*CHECKSUMS_END\s*-->",
    flags=re.DOTALL | re.IGNORECASE,
)
RELEASE_TITLE_COMMENT_RE = re.compile(
    r"^\s*<!--\s*release-title\s*:.*?-->\s*\n?",
    flags=re.MULTILINE | re.IGNORECASE,
)
UNRESOLVED_PLACEHOLDER_RE = re.compile(
    r"\{\{(?:WIN|MAC|APK)_(?:SIZE|SHA256)\}\}"
)


def compute_asset_info(path: Path, expected_name: str) -> dict[str, object]:
    if not path.is_file():
        raise SystemExit(f"[ERROR] Asset file not found: {path}")
    if path.name != expected_name:
        raise SystemExit(
            f"[ERROR] Unexpected asset filename '{path.name}' (expected '{expected_name}')"
        )
    size_bytes = path.stat().st_size
    if size_bytes <= 0:
        raise SystemExit(f"[ERROR] Asset file is empty: {path}")

    hasher = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            hasher.update(chunk)

    sha_upper = hasher.hexdigest().upper()
    size_mb = f"{size_bytes / (1024 * 1024):.2f} MB"
    return {
        "name": path.name,
        "path": str(path),
        "size_bytes": size_bytes,
        "size_mb": size_mb,
        "sha256": sha_upper,
        "sha256_lower": sha_upper.lower(),
    }


def build_checksum_table(assets: list[dict[str, object]]) -> str:
    lines = [
        "| 资产文件名 | 文件大小 | SHA-256 校验和 |",
        "| :--- | :--- | :--- |",
    ]
    for item in assets:
        lines.append(f"| {item['name']} | {item['size_mb']} | {item['sha256']} |")
    return "\n".join(lines)


def update_markdown_table_rows(text: str, assets: list[dict[str, object]]) -> str:
    by_name = {str(a["name"]): a for a in assets}
    updated_lines: list[str] = []
    for line in text.splitlines():
        replaced = False
        stripped = line.strip()
        if stripped.startswith("|") and stripped.endswith("|"):
            for name, asset in by_name.items():
                if name in stripped:
                    updated_lines.append(
                        f"| {asset['name']} | {asset['size_mb']} | {asset['sha256']} |"
                    )
                    replaced = True
                    break
        if not replaced:
            updated_lines.append(line)
    trailing_newline = "\n" if text.endswith("\n") else ""
    return "\n".join(updated_lines) + trailing_newline


def verify_rendered_notes(rendered: str, assets: list[dict[str, object]]) -> None:
    unresolved = UNRESOLVED_PLACEHOLDER_RE.findall(rendered)
    if unresolved:
        raise SystemExit(f"[ERROR] Unresolved checksum placeholder(s): {unresolved}")

    lines = rendered.splitlines()
    for asset in assets:
        name = str(asset["name"])
        sha = str(asset["sha256"])
        matched = any(name in line and sha in line.upper() for line in lines)
        if not matched:
            raise SystemExit(
                f"[ERROR] Rendered release notes missing checksum row for '{name}' "
                f"(expected SHA-256 {sha}). Ensure docs/releases/vX.Y.Z.md contains either "
                "a checksum table row with the exact asset filename, {{WIN/MAC/APK_SHA256}} "
                "placeholders, or a <!-- CHECKSUMS_START -->...<!-- CHECKSUMS_END --> block."
            )


def main() -> int:
    parser = argparse.ArgumentParser(description="Render release notes with exact checksums.")
    parser.add_argument("--notes", required=True, help="Source docs/releases/vX.Y.Z.md path")
    parser.add_argument("--version", required=True, help="Release version without leading v (X.Y.Z)")
    parser.add_argument("--win", required=True, help="Path to Windows GUI zip asset")
    parser.add_argument("--mac", required=True, help="Path to macOS universal2 zip asset")
    parser.add_argument("--apk", required=True, help="Path to Android Xposed arm64 APK asset")
    parser.add_argument("--out", required=True, help="Destination path for rendered markdown")
    parser.add_argument("--summary-json", default="", help="Optional JSON summary output path")
    args = parser.parse_args()

    version = args.version.strip().lstrip("vV")
    notes_path = Path(args.notes)
    if not notes_path.is_file():
        raise SystemExit(f"[ERROR] Source release notes not found: {notes_path}")

    win_info = compute_asset_info(Path(args.win), f"GBF_Accelerator_v{version}_GUI.zip")
    mac_info = compute_asset_info(Path(args.mac), f"GBF_Accelerator_v{version}_macOS_universal2.zip")
    apk_info = compute_asset_info(Path(args.apk), f"GBF_Accelerator_v{version}_Xposed_arm64.apk")
    assets = [win_info, mac_info, apk_info]

    rendered = notes_path.read_text(encoding="utf-8")
    rendered = RELEASE_TITLE_COMMENT_RE.sub("", rendered)

    # 1. Replace explicit placeholders if present.
    replacements = {
        "{{WIN_SIZE}}": str(win_info["size_mb"]),
        "{{WIN_SHA256}}": str(win_info["sha256"]),
        "{{MAC_SIZE}}": str(mac_info["size_mb"]),
        "{{MAC_SHA256}}": str(mac_info["sha256"]),
        "{{APK_SIZE}}": str(apk_info["size_mb"]),
        "{{APK_SHA256}}": str(apk_info["sha256"]),
    }
    for token, value in replacements.items():
        rendered = rendered.replace(token, value)

    # 2. Replace explicit checksum block markers if present.
    if CHECKSUM_BLOCK_RE.search(rendered):
        rendered = CHECKSUM_BLOCK_RE.sub(build_checksum_table(assets), rendered)

    # 3. Normalize/update existing GFM table rows matching exact release filenames.
    rendered = update_markdown_table_rows(rendered, assets)

    verify_rendered_notes(rendered, assets)

    out_path = Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(rendered, encoding="utf-8", newline="\n")

    if args.summary_json:
        summary_path = Path(args.summary_json)
        summary_path.parent.mkdir(parents=True, exist_ok=True)
        summary_path.write_text(
            json.dumps({"version": version, "assets": assets}, ensure_ascii=False, indent=2) + "\n",
            encoding="utf-8",
            newline="\n",
        )

    for item in assets:
        print(f"{item['name']} | {item['size_mb']} ({item['size_bytes']} B) | {item['sha256']}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
