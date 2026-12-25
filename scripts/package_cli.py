#!/usr/bin/env python3
"""Build CLI tarballs, wheels and npm packages. Never publishes."""

from __future__ import annotations

import argparse
import gzip
import json
import os
import re
import shutil
import subprocess
import tarfile
import tempfile
from contextlib import contextmanager
from pathlib import Path
from typing import Iterator, NamedTuple

ROOT = Path(__file__).resolve().parent.parent
NOTICES = ("LICENSE", "NOTICE", "THIRD-PARTY-NOTICES")
MACOSX_DEPLOYMENT_TARGET = "13.0"
PLATFORM_README = "Platform binary for [holon-types](https://www.npmjs.com/package/holon-types). Install `holon-types` instead.\n"


class Target(NamedTuple):
    goos: str
    goarch: str

    @property
    def platform(self) -> str: return f"{self.goos}_{self.goarch}"

    @property
    def npm_cpu(self) -> str: return "x64" if self.goarch == "amd64" else "arm64"

    @property
    def npm_name(self) -> str: return f"holon-types-{self.goos}-{self.npm_cpu}"


TARGETS = tuple(Target(os, arch) for os in ("darwin", "linux") for arch in ("amd64", "arm64"))
VERSION_PATTERN = re.compile(r"[0-9]+\.[0-9]+\.[0-9]+(?:-(?:alpha|beta|rc|dev)\.[0-9]+)?")


def write_tarball(archive: Path, binary: Path) -> None:
    entries = ((binary, "holon", 0o755), *((ROOT / n, n, 0o644) for n in NOTICES))
    with archive.open("wb") as raw, gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as gz, tarfile.open(fileobj=gz, mode="w") as tar:
        for path, name, mode in entries:
            entry = tarfile.TarInfo(name)
            entry.size, entry.mode = path.stat().st_size, mode
            with path.open("rb") as contents:
                tar.addfile(entry, contents)


def wheel_tags(binary: Path, target: Target) -> list[str]:
    """Return the wheel tags of a binary built for target: never label dynamic Linux as musl-compatible."""
    if target.goos == "darwin":
        return [f"macosx_{MACOSX_DEPLOYMENT_TARGET.replace('.', '_')}_{'x86_64' if target.goarch == 'amd64' else 'arm64'}"]
    from elftools.elf.elffile import ELFFile

    with binary.open("rb") as stream:
        if any(segment["p_type"] in ("PT_DYNAMIC", "PT_INTERP") for segment in ELFFile(stream).iter_segments()):
            raise ValueError("Linux binaries must be static (no PT_DYNAMIC or PT_INTERP)")
    arch = "x86_64" if target.goarch == "amd64" else "aarch64"
    return [f"manylinux_2_17_{arch}", f"manylinux2014_{arch}", f"musllinux_1_2_{arch}"]


def build_binary(binary: Path, target: Target, version: str) -> None:
    env = os.environ | {"CGO_ENABLED": "1", "GOOS": target.goos, "GOARCH": target.goarch, "MACOSX_DEPLOYMENT_TARGET": MACOSX_DEPLOYMENT_TARGET}
    ldflags, tags = f"-s -w -X main.version={version}", ""
    if target.goos == "linux":
        ldflags, tags = f"{ldflags} -extldflags -static", "netgo,osusergo"
    subprocess.run(["go", "run", "./scripts/flong", "internal/flong/lib", target.platform], cwd=ROOT, check=True)
    subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-tags", tags, "-ldflags", ldflags, "-o", str(binary), "./cmd/holon"], cwd=ROOT, env=env, check=True)


@contextmanager
def staged(prefix: str) -> Iterator[Path]:
    with tempfile.TemporaryDirectory(prefix=prefix) as directory:
        package = Path(directory)
        for name in NOTICES:
            shutil.copyfile(ROOT / name, package / name)
        yield package


def install_exec(source: Path, dest: Path) -> None:
    dest.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(source, dest)
    dest.chmod(0o755)


def write_wheel(dist: Path, metadata: dict, settings: dict, source: Path, binary: Path | None = None) -> None:
    """Build a pdm wheel from source with license files and optional binary."""
    from pdm.backend.wheel import WheelBuilder

    with staged("holon-wheel-") as package:
        shutil.copytree(source, package, ignore=shutil.ignore_patterns("create", "__pycache__"), dirs_exist_ok=True)
        if binary is not None:
            install_exec(binary, package / "holon_types/bin/holon")
            shutil.copyfile(ROOT / "README.md", package / "README.md")
        with WheelBuilder(package, settings) as builder:
            builder.config.metadata.update(metadata)
            builder.build(str(dist))


def write_npm_package(dist: Path, manifest: dict, source: Path, executable: str, readme: str) -> None:
    with staged("holon-npm-") as package:
        install_exec(source, package / "bin" / executable)
        (package / "README.md").write_text(readme)
        (package / "package.json").write_text(json.dumps(manifest, indent=2) + "\n")
        subprocess.run(["npm", "pack", "--ignore-scripts", "--offline", "--pack-destination", str(dist)], cwd=package, check=True)


def write_launchers(dist: Path, version: str) -> None:
    """Write the packages without a binary: holon-types on npm, and create-holon-app on npm and PyPI."""
    platforms = {"optionalDependencies": {target.npm_name: version for target in TARGETS}}
    for name, executable, readme, dependencies in (("launcher", "holon.js", ROOT, platforms), ("create", "create-holon-app.js", ROOT / "packaging/npm/create", {"dependencies": {"holon-types": version}})):
        source = ROOT / "packaging/npm" / name
        manifest = json.loads((source / "package.json").read_text()) | {"version": version} | dependencies
        write_npm_package(dist, manifest, source / "bin" / executable, executable, (readme / "README.md").read_text())
    write_wheel(dist, {"version": version, "dependencies": [f"holon-types=={version}"]}, {}, ROOT / "packaging/pypi/create")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", default="0.0.1")
    parser.add_argument("--target", choices=[target.platform for target in TARGETS])
    parser.add_argument("--format", action="append", choices=["tarball", "wheel", "npm-platform", "launcher"], dest="formats")
    parser.add_argument("--out", type=Path, default=ROOT / "dist")
    args = parser.parse_args()
    if not VERSION_PATTERN.fullmatch(args.version):
        parser.error("version must be X.Y.Z or X.Y.Z-{alpha,beta,rc,dev}.N")
    formats = set(args.formats or ["tarball"])
    if formats - {"launcher"} and not args.target:
        parser.error("--target is required for tarball, wheel and npm-platform")
    dist = args.out.resolve()
    dist.mkdir(parents=True, exist_ok=True)
    if "launcher" in formats:
        write_launchers(dist, args.version)
    if formats == {"launcher"}:
        return
    target = Target(*args.target.split("_"))
    with tempfile.TemporaryDirectory(prefix="holon-package-") as directory:
        binary = Path(directory) / "holon"
        build_binary(binary, target, args.version)
        tags = wheel_tags(binary, target)
        if "tarball" in formats:
            write_tarball(dist / f"holon_{args.version}_{target.platform}.tar.gz", binary)
        if "wheel" in formats:
            write_wheel(dist, {"version": args.version}, {"--python-tag": "py3", "--py-limited-api": "none", "--plat-name": tags}, ROOT / "packaging/pypi", binary)
        if "npm-platform" in formats:
            manifest = {
                "name": target.npm_name, "version": args.version,
                "description": f"holon CLI binary for {target.goos}-{target.npm_cpu}; install holon-types instead",
                "repository": {"type": "git", "url": "git+https://github.com/holon-sh/cli.git"},
                "license": "Apache-2.0", "os": [target.goos], "cpu": [target.npm_cpu],
            }
            write_npm_package(dist, manifest, binary, "holon", PLATFORM_README)


if __name__ == "__main__":
    main()
