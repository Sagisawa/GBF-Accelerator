#!/usr/bin/env python3
"""Validate release metadata consistency across Go, Web, Android, and release docs."""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path


SEMVER_TAG_RE = re.compile(r"^v(\d+\.\d+\.\d+(?:-[0-9A-Za-z.]+)?)$")
OUTER_QUOTES = "\"'“”‘’《》「」『』"


def read_text(path: Path) -> str:
    if not path.is_file():
        raise SystemExit(f"[ERROR] Required file not found: {path}")
    return path.read_text(encoding="utf-8")


def extract_single(pattern: str, text: str, label: str, path: Path) -> str:
    matches = re.findall(pattern, text, flags=re.MULTILINE)
    if len(matches) != 1:
        raise SystemExit(
            f"[ERROR] Expected exactly 1 match for {label} in {path}, found {len(matches)}"
        )
    return matches[0].strip()


def clean_title_fragment(text: str) -> str:
    cleaned = text.strip()
    while len(cleaned) >= 2 and cleaned[0] in OUTER_QUOTES and cleaned[-1] in OUTER_QUOTES:
        cleaned = cleaned[1:-1].strip()
    return cleaned


def extract_release_title(notes_text: str, tag_name: str, override: str) -> str:
    if override.strip():
        raw = override.strip()
        if raw.startswith(f"{tag_name} - "):
            suffix = clean_title_fragment(raw[len(f"{tag_name} - "):])
        else:
            suffix = clean_title_fragment(raw)
        if not suffix:
            raise SystemExit("[ERROR] Release title override produced an empty summary")
        return f"{tag_name} - {suffix}"

    comment_match = re.search(
        r"<!--\s*release-title\s*:\s*(.+?)\s*-->", notes_text, flags=re.IGNORECASE
    )
    if comment_match:
        raw = comment_match.group(1).strip()
        if raw.startswith(f"{tag_name} - "):
            suffix = clean_title_fragment(raw[len(f"{tag_name} - "):])
        else:
            suffix = clean_title_fragment(raw)
        if suffix:
            return f"{tag_name} - {suffix}"

    summary_match = re.search(
        r"^\s*>\s*版本定位[：:]\s*(.+?)\s*$", notes_text, flags=re.MULTILINE
    )
    if summary_match:
        suffix = clean_title_fragment(summary_match.group(1))
        if suffix:
            return f"{tag_name} - {suffix}"

    raise SystemExit(
        "[ERROR] Unable to determine release title. Provide --title, add "
        "'<!-- release-title: vX.Y.Z - 摘要 -->', or include '> 版本定位：摘要' in release notes."
    )


def warn_if_bold_syntax(notes_text: str, notes_path: Path) -> None:
    in_fence = False
    offending_lines: list[int] = []
    for idx, line in enumerate(notes_text.splitlines(), start=1):
        stripped = line.strip()
        if stripped.startswith("```"):
            in_fence = not in_fence
            continue
        if in_fence:
            continue
        if "**" in line:
            offending_lines.append(idx)
    if offending_lines:
        line_list = ", ".join(str(n) for n in offending_lines[:10])
        print(
            f"::warning file={notes_path.as_posix()}::Release notes contain '**' bold syntax "
            f"on line(s): {line_list}. Check gbf-release style guidelines.",
            file=sys.stderr,
        )


def write_github_output(output_path: Path, values: dict[str, str]) -> None:
    with output_path.open("a", encoding="utf-8", newline="\n") as fh:
        for key, value in values.items():
            if "\n" in value or "\r" in value:
                raise SystemExit(f"[ERROR] Output value for {key} contains newline characters")
            fh.write(f"{key}={value}\n")


def main() -> int:
    parser = argparse.ArgumentParser(description="Validate GBF-Accelerator release metadata.")
    parser.add_argument("--repo-root", default=".", help="Repository root directory")
    parser.add_argument(
        "--tag",
        default="",
        help="Target release tag (e.g. v2.7.0). Defaults to v<AppVersion> from config.go.",
    )
    parser.add_argument("--title", default="", help="Optional Chinese release title override")
    parser.add_argument("--github-output", default="", help="Path to $GITHUB_OUTPUT file")
    args = parser.parse_args()

    root = Path(args.repo_root).resolve()

    config_path = root / "engine" / "config" / "config.go"
    web_pkg_path = root / "web" / "package.json"
    gradle_path = root / "android" / "xposed" / "build.gradle.kts"
    kotlin_path = (
        root
        / "android"
        / "xposed"
        / "src"
        / "main"
        / "java"
        / "com"
        / "sagisawa"
        / "gbfaccelerator"
        / "core"
        / "EmbeddedCoreManager.kt"
    )
    changelog_path = root / "CHANGELOG.md"

    config_version = extract_single(
        r'^\s*const\s+AppVersion\s*=\s*"([^"]+)"',
        read_text(config_path),
        "AppVersion",
        config_path,
    )

    tag_name = args.tag.strip() or f"v{config_version}"
    tag_match = SEMVER_TAG_RE.match(tag_name)
    if not tag_match:
        raise SystemExit(
            f"[ERROR] Invalid release tag '{tag_name}'. Expected semver tag like v2.7.0."
        )
    expected_version = tag_match.group(1)

    errors: list[str] = []
    if config_version != expected_version:
        errors.append(
            f"engine/config/config.go AppVersion='{config_version}' != tag version '{expected_version}'"
        )

    web_pkg = json.loads(read_text(web_pkg_path))
    web_version = str(web_pkg.get("version", "")).strip()
    if web_version != expected_version:
        errors.append(
            f"web/package.json version='{web_version}' != expected '{expected_version}'"
        )

    gradle_text = read_text(gradle_path)
    gradle_version_name = extract_single(
        r'^\s*versionName\s*=\s*"([^"]+)"', gradle_text, "versionName", gradle_path
    )
    gradle_version_code = extract_single(
        r"^\s*versionCode\s*=\s*(\d+)", gradle_text, "versionCode", gradle_path
    )
    if gradle_version_name != expected_version:
        errors.append(
            f"android/xposed/build.gradle.kts versionName='{gradle_version_name}' != expected '{expected_version}'"
        )

    kotlin_text = read_text(kotlin_path)
    kt_version = extract_single(
        r'^\s*const\s+val\s+MODULE_VERSION\s*=\s*"([^"]+)"',
        kotlin_text,
        "MODULE_VERSION",
        kotlin_path,
    )
    kt_version_code = extract_single(
        r"^\s*const\s+val\s+MODULE_VERSION_CODE\s*=\s*(\d+)",
        kotlin_text,
        "MODULE_VERSION_CODE",
        kotlin_path,
    )
    if kt_version != expected_version:
        errors.append(
            f"EmbeddedCoreManager.kt MODULE_VERSION='{kt_version}' != expected '{expected_version}'"
        )
    if kt_version_code != gradle_version_code:
        errors.append(
            f"EmbeddedCoreManager.kt MODULE_VERSION_CODE={kt_version_code} != "
            f"build.gradle.kts versionCode={gradle_version_code}"
        )

    notes_rel = Path("docs") / "releases" / f"{tag_name}.md"
    notes_path = root / notes_rel
    if not notes_path.is_file():
        errors.append(f"Release notes file missing: {notes_rel.as_posix()}")

    changelog_text = read_text(changelog_path)
    if tag_name not in changelog_text:
        errors.append(f"CHANGELOG.md does not mention {tag_name}")

    if errors:
        for err in errors:
            print(f"[ERROR] {err}", file=sys.stderr)
        return 1

    notes_text = read_text(notes_path)
    release_title = extract_release_title(notes_text, tag_name, args.title)
    warn_if_bold_syntax(notes_text, notes_rel)

    outputs = {
        "tag_name": tag_name,
        "version": expected_version,
        "release_title": release_title,
        "notes_file": notes_rel.as_posix(),
        "module_version_code": gradle_version_code,
    }

    if args.github_output:
        write_github_output(Path(args.github_output), outputs)

    print(json.dumps(outputs, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
