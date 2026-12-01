#!/usr/bin/env python3
"""构建发布产物：前端 → 静态二进制（前端已嵌入）→ 安装包 → Docker 镜像。

用法（仓库根；需要 Go 1.26、Node v24.16.0 + npm 11.16.0、Python ≥3.11，构建镜像需要 Docker）：
    python3 -I scripts/release-build.py v0.1.1 --no-push              # 只构建
    python3 -I scripts/release-build.py v0.1.1                        # 构建并推送镜像
    python3 -I scripts/release-build.py v0.0.0-dev --snapshot --skip-image --no-push   # 本机试构建

约定：
- 版本必须与 HEAD 上的 git 标签一致（--snapshot 例外）；工作树必须干净；dist/ 与 var/ 不入库。
- 前端工作区默认 var/ui-work：不存在时从固定公网源准备并完整构建，已存在时增量构建。
- Go 依赖按 GOPROXY 下载（国内可设 GOPROXY=https://goproxy.cn,direct），go.sum 校验。
- 构建信息注入 internal/buildinfo：Version/Commit/BuildTime（提交时间）。
- 产物在 dist/<版本>/：二进制、tar 包、SHA256SUMS、release.json、image-context/。
- 镜像推 <版本>、<主>.<次>，正式版另推 latest。
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import shutil
import subprocess
import sys
import tarfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DIST = ROOT / "dist"
EMBED = ROOT / "native/internal/uiembed/public"
UI_WORKSPACE = ROOT / "var/ui-work"
UI_PUBLIC = UI_WORKSPACE / "release/public"
DEFAULT_IMAGE = "yong29/wscyber"


def die(message: str) -> "NoReturn":
    print("release-build: " + message, file=sys.stderr)
    raise SystemExit(1)


def run(cmd: list[str], env: dict[str, str] | None = None, cwd: Path = ROOT) -> None:
    print("+ " + " ".join(cmd), flush=True)
    subprocess.run(cmd, cwd=cwd, env=env, check=True)


def git(*args: str) -> str:
    return subprocess.run(["git", *args], cwd=ROOT, check=True, capture_output=True, text=True).stdout.strip()


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def image_tags(repo: str, version: str) -> list[str]:
    number = version.lstrip("v")
    major_minor = ".".join(number.split(".")[:2])
    tags = [number]
    if major_minor != number:
        tags.append(major_minor)
    if "-" not in number:
        tags.append("latest")
    return [f"{repo}:{tag}" for tag in tags]


def check_release_point(version: str, snapshot: bool) -> tuple[str, int]:
    if git("status", "--porcelain"):
        die("工作树不干净；发布构建要求先提交（dist/、var/ 已在 .gitignore）")
    commit = git("rev-parse", "HEAD")
    epoch = int(git("log", "-1", "--format=%ct"))
    if snapshot:
        return commit, epoch
    tag = git("describe", "--tags", "--exact-match", "HEAD")
    if tag != version:
        die(f"HEAD 上的标签是 {tag!r}，与版本 {version!r} 不一致；先 git tag {version} 并提交")
    return commit, epoch


def rebuild_ui() -> None:
    script = ["python3", "-I", "scripts/cyber-ui-build.py"]
    if (UI_WORKSPACE / "prepared.json").is_file():
        run(script + ["rebuild", "--workspace", str(UI_WORKSPACE)])
    else:
        UI_WORKSPACE.parent.mkdir(parents=True, exist_ok=True)
        run(script + ["prepare", "--workspace", str(UI_WORKSPACE)])
        run(script + ["build", "--workspace", str(UI_WORKSPACE)])
    if not (UI_PUBLIC / ".wscyber-ui.json").is_file():
        die(f"{UI_PUBLIC} 缺少构建清单，前端构建未成功")


def embed_ui() -> None:
    EMBED.mkdir(parents=True, exist_ok=True)
    for child in EMBED.iterdir():
        if child.name == ".placeholder":
            continue
        if child.is_dir():
            shutil.rmtree(child)
        else:
            child.unlink()
    for child in UI_PUBLIC.iterdir():
        target = EMBED / child.name
        if child.is_dir():
            shutil.copytree(child, target)
        else:
            shutil.copy2(child, target)


def build_binary(out: Path, version: str, commit: str, epoch: int) -> dict:
    build_time = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(epoch))
    ldflags = " ".join([
        "-s", "-w",
        "-X", f"wscyber/native/internal/buildinfo.Version={version}",
        "-X", f"wscyber/native/internal/buildinfo.Commit={commit}",
        "-X", f"wscyber/native/internal/buildinfo.BuildTime={build_time}",
    ])
    env = {
        **os.environ,
        "CGO_ENABLED": "0",
        "GOMAXPROCS": "2",
        "GOGC": "30",
        "GOTOOLCHAIN": "local",
        "SOURCE_DATE_EPOCH": str(epoch),
    }
    out.parent.mkdir(parents=True, exist_ok=True)
    # overlay 需要先有固定上游模块源码；其余缺失模块由 go build 按 GOPROXY 下载（go.sum 校验）。
    run(["go", "-C", "native", "mod", "download", "github.com/chainreactors/cyber"], env=env)
    run([
        "python3", "-I", "scripts/cyber-go-overlay.py", "--",
        "build", "-p", "1", "-trimpath", "-buildvcs=false",
        "-ldflags", ldflags, "-o", str(out), "./cmd/wscyber-hub",
    ], env=env)
    result = subprocess.run([str(out), "version", "--json"], check=True, capture_output=True, text=True).stdout
    info = json.loads(result)
    if info.get("version") != version or info.get("commit") != commit:
        die(f"二进制版本核验失败：{result.strip()}")
    if not info.get("ui_manifest_sha256"):
        die("二进制未嵌入前端（ui_manifest_sha256 为空）")
    print("version: " + result.strip(), flush=True)
    return info


def package(version: str, binary: Path, info: dict) -> tuple[Path, Path]:
    name = f"wscyber-hub_{version}_linux_amd64"
    stage = DIST / version / name
    if stage.exists():
        shutil.rmtree(stage)
    stage.mkdir(parents=True)
    shutil.copy2(binary, stage / "wscyber-hub")
    for extra in ("LICENSE", "README.md"):
        shutil.copy2(ROOT / extra, stage / extra)
    tarball = DIST / version / f"{name}.tar.gz"
    with tarfile.open(tarball, "w:gz", compresslevel=6) as archive:
        for item in sorted(stage.iterdir()):
            archive.add(item, arcname=f"{name}/{item.name}")
    (DIST / version / "SHA256SUMS").write_text(f"{sha256_file(tarball)}  {tarball.name}\n")
    release = {
        "version": version,
        "commit": info["commit"],
        "build_time": info["build_time"],
        "schema": info["schema"],
        "cyber_commit": info["cyber_commit"],
        "ui_commit": info["ui_commit"],
        "ui_manifest_sha256": info["ui_manifest_sha256"],
        "tarball": {"file": tarball.name, "sha256": sha256_file(tarball)},
    }
    (DIST / version / "release.json").write_text(json.dumps(release, ensure_ascii=False, indent=2) + "\n")
    return tarball, stage


def build_image(version: str, binary: Path, repo: str) -> None:
    context = DIST / version / "image-context"
    if context.exists():
        shutil.rmtree(context)
    context.mkdir(parents=True)
    shutil.copy2(binary, context / "wscyber-hub")
    licenses = context / "licenses"
    licenses.mkdir()
    for item in sorted((ROOT / "native").glob("*licenses.json")):
        shutil.copy2(item, licenses / item.name)
    tags = image_tags(repo, version)
    cmd = ["docker", "build", "--build-arg", f"VERSION={version}", "-f", "native/deploy/docker/Dockerfile"]
    mirror = os.environ.get("WSCYBER_DEBIAN_MIRROR")
    if mirror:
        cmd += ["--build-arg", f"DEBIAN_MIRROR={mirror}"]
    security = os.environ.get("WSCYBER_DEBIAN_SECURITY", "http://deb.debian.org/debian-security")
    cmd += ["--build-arg", f"DEBIAN_SECURITY={security}"]
    for tag in tags:
        cmd += ["-t", tag]
    cmd.append(str(context))
    run(cmd)


def main() -> int:
    parser = argparse.ArgumentParser(description="构建 wscyber 发布产物")
    parser.add_argument("version", help="版本号，如 v0.1.0（必须与 HEAD 标签一致）")
    parser.add_argument("--image-repo", default=DEFAULT_IMAGE, help=f"Docker 镜像仓库（默认 {DEFAULT_IMAGE}）")
    parser.add_argument("--skip-ui", action="store_true", help="复用现有 var/ui-work/release/public")
    parser.add_argument("--skip-image", action="store_true", help="不构建 Docker 镜像")
    parser.add_argument("--no-push", action="store_true", help="只构建，不推送镜像")
    parser.add_argument("--push-only", action="store_true", help="只推送已构建的镜像")
    parser.add_argument("--snapshot", action="store_true", help="允许未打标签的快照构建")
    args = parser.parse_args()

    version = args.version
    if not version.startswith("v"):
        die("版本号必须以 v 开头，如 v0.1.0")
    if version == "v0.0.0-dev" and not args.snapshot:
        die("v0.0.0-dev 需要 --snapshot")

    if not args.push_only:
        commit, epoch = check_release_point(version, args.snapshot)
        if not args.skip_ui:
            rebuild_ui()
        embed_ui()
        binary = DIST / version / "wscyber-hub"
        info = build_binary(binary, version, commit, epoch)
        tarball, _ = package(version, binary, info)
        print(f"安装包: {tarball}（{tarball.stat().st_size / 1e6:.1f} MB）", flush=True)
        if not args.skip_image:
            build_image(version, binary, args.image_repo)

    if not args.no_push:
        for tag in image_tags(args.image_repo, version):
            run(["docker", "push", tag])

    return 0


if __name__ == "__main__":
    raise SystemExit(main())
