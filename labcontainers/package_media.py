#!/usr/bin/env python3
"""Build an offline ISO (label LCLH) carrying Longhorn v1.13.0 Linux + Windows candidate images."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile


MANAGER_IMAGE = "ghcr.io/appmana/longhorn-manager:v1.13.0-lab.1"
ENGINE_IMAGE_A = "ghcr.io/appmana/longhorn-engine:v1.13.0-lab.1"
ENGINE_IMAGE_B = "ghcr.io/appmana/longhorn-engine:v1.13.0-lab.2"
IM_IMAGE = "ghcr.io/appmana/longhorn-instance-manager:v1.13.0-lab.1"
CSI_PROXY_RED = "ghcr.io/appmana/csi-proxy:v1.13.0-lab.red"
CSI_PROXY_GREEN = "ghcr.io/appmana/csi-proxy:v1.13.0-lab.1"
WIN_REGISTRAR = "longhornio/csi-node-driver-registrar:v2.18.0"

LINUX_SIDECARS = [
    "longhornio/csi-attacher:v4.13.0",
    "longhornio/csi-provisioner:v6.3.0",
    "longhornio/csi-resizer:v2.2.1",
    "longhornio/csi-snapshotter:v8.6.0",
    "longhornio/csi-node-driver-registrar:v2.18.0",
    "longhornio/livenessprobe:v2.20.0",
    "longhornio/longhorn-ui:v1.13.0",
    "longhornio/longhorn-share-manager:v1.13.0",
    "longhornio/backing-image-manager:v1.13.0",
    "docker.io/library/alpine:3.20",
]


def run(cmd, cwd=None, env=None):
    merged_env = os.environ.copy()
    merged_env["GOWORK"] = "off"
    if env:
        merged_env.update(env)
    print("+", " ".join(str(x) for x in cmd), flush=True)
    subprocess.run(cmd, cwd=cwd, env=merged_env, check=True)


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def merge_oci_archives(archives: list[tuple[Path, str]], dest_tar: Path) -> None:
    """Merge multiple single-image OCI archives into one deduplicated OCI archive."""
    seen_blobs: set[str] = set()
    manifests: list[dict] = []

    with tarfile.open(dest_tar, "w") as out_tar:
        oci_layout = json.dumps({"imageLayoutVersion": "1.0.0"}).encode()
        info = tarfile.TarInfo("oci-layout")
        info.size = len(oci_layout)
        out_tar.addfile(info, fileobj=_bytes_io(oci_layout))

        for archive_path, image_ref in archives:
            with tarfile.open(archive_path, "r:*") as in_tar:
                idx = json.load(in_tar.extractfile("index.json"))
                for desc in idx["manifests"]:
                    ref_names = [image_ref]
                    if "/" not in image_ref.split("/")[0] or ("." not in image_ref.split("/")[0] and ":" not in image_ref.split("/")[0]):
                        ref_names.append(f"docker.io/{image_ref}")
                    for ref_name in ref_names:
                        desc_copy = dict(desc)
                        ann = dict(desc_copy.get("annotations") or {})
                        ann["io.containerd.image.name"] = ref_name
                        ann["org.opencontainers.image.ref.name"] = ref_name
                        desc_copy["annotations"] = ann
                        manifests.append(desc_copy)

                for member in in_tar.getmembers():
                    if not member.name.startswith("blobs/sha256/") or not member.isfile():
                        continue
                    if member.name in seen_blobs:
                        continue
                    seen_blobs.add(member.name)
                    data = in_tar.extractfile(member).read()
                    binfo = tarfile.TarInfo(member.name)
                    binfo.size = len(data)
                    out_tar.addfile(binfo, fileobj=_bytes_io(data))

        index_bytes = json.dumps(
            {
                "schemaVersion": 2,
                "mediaType": "application/vnd.oci.image.index.v1+json",
                "manifests": manifests,
            },
            indent=2,
        ).encode()
        iinfo = tarfile.TarInfo("index.json")
        iinfo.size = len(index_bytes)
        out_tar.addfile(iinfo, fileobj=_bytes_io(index_bytes))


def _bytes_io(data: bytes):
    import io

    return io.BytesIO(data)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repos-root", type=Path, required=True, help="Directory containing forks-longhorn* repos")
    parser.add_argument("--output-iso", type=Path, required=True, help="Destination path for longhorn-media.iso")
    parser.add_argument("--builder", default="appmana-csi-security", help="Buildx builder for COPY-only WCOW images")
    args = parser.parse_args()

    repos = args.repos_root.resolve()
    mgr_repo = repos / "forks-longhorn-manager"
    eng_repo = repos / "forks-longhorn-engine"
    im_repo = repos / "forks-longhorn-instance-manager"
    csip_repo = repos / "forks-csi-proxy"
    lh_repo = repos / "forks-longhorn"

    with tempfile.TemporaryDirectory(prefix="lh-media-") as tmp:
        work = Path(tmp)
        stage = work / "iso"
        bins = work / "bins"
        oci_dir = work / "oci"
        debs = stage / "debs"
        for d in (stage, bins, oci_dir, debs):
            d.mkdir(parents=True, exist_ok=True)

        mgr_sha = subprocess.check_output(["git", "-C", str(mgr_repo), "rev-parse", "--short=12", "HEAD"], text=True).strip()
        im_sha = subprocess.check_output(["git", "-C", str(im_repo), "rev-parse", "--short=12", "HEAD"], text=True).strip()

        # 1. Build Linux & Windows binaries
        mgr_ldflags = (
            f"-X github.com/longhorn/longhorn-manager/meta.Version=v1.13.0 "
            f"-X github.com/longhorn/longhorn-manager/meta.GitCommit={mgr_sha}"
        )
        run(
            ["go", "build", "-mod=vendor", "-trimpath", "-ldflags", mgr_ldflags + " -extldflags -static -s", "-o", str(bins / "longhorn-manager"), "."],
            cwd=mgr_repo,
            env={"CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": "amd64"},
        )
        run(
            ["go", "build", "-mod=vendor", "-trimpath", "-ldflags", mgr_ldflags, "-o", str(bins / "longhorn-manager.exe"), "."],
            cwd=mgr_repo,
            env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64"},
        )
        run(
            ["go", "build", "-mod=vendor", "-trimpath", "-o", str(bins / "longhorn-windows-csi.exe"), "./cmd/longhorn-windows-csi"],
            cwd=mgr_repo,
            env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64"},
        )
        run(
            ["go", "test", "-mod=vendor", "-c", "-o", str(stage / "app_windows.test.exe"), "./app"],
            cwd=mgr_repo,
            env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64"},
        )

        for suffix, commit_id in (("a", "lab1130a0001"), ("b", "lab1130b0002")):
            eng_ldflags = f"-X main.Version=v1.13.0 -X main.GitCommit={commit_id}"
            run(
                ["go", "build", "-mod=vendor", "-trimpath", "-ldflags", eng_ldflags, "-o", str(bins / f"longhorn-{suffix}"), "."],
                cwd=eng_repo,
                env={"CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": "amd64"},
            )
            run(
                ["go", "build", "-mod=vendor", "-trimpath", "-ldflags", eng_ldflags, "-o", str(bins / f"longhorn-{suffix}.exe"), "."],
                cwd=eng_repo,
                env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64"},
            )

        im_ldflags = f"-X main.Version=v1.13.0 -X main.GitCommit={im_sha}"
        run(
            ["go", "build", "-mod=vendor", "-trimpath", "-ldflags", im_ldflags, "-o", str(bins / "longhorn-instance-manager"), "."],
            cwd=im_repo,
            env={"CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": "amd64"},
        )
        run(
            ["go", "build", "-mod=vendor", "-trimpath", "-ldflags", im_ldflags, "-o", str(bins / "longhorn-instance-manager.exe"), "."],
            cwd=im_repo,
            env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64"},
        )

        run(
            ["go", "build", "-trimpath", "-o", str(bins / "csi-proxy.exe"), "./cmd/csi-proxy"],
            cwd=csip_repo,
            env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64"},
        )

        # 2. Build Linux candidate images & export linux-longhorn.tar
        for sidecar in ["longhornio/longhorn-manager:v1.13.0", "longhornio/longhorn-engine:v1.13.0", "longhornio/longhorn-instance-manager:v1.13.0", *LINUX_SIDECARS]:
            run(["docker", "pull", "--platform", "linux/amd64", sidecar])

        linux_specs = [
            (MANAGER_IMAGE, "longhornio/longhorn-manager:v1.13.0", "longhorn-manager", "/usr/local/sbin/longhorn-manager"),
            (ENGINE_IMAGE_A, "longhornio/longhorn-engine:v1.13.0", "longhorn-a", "/usr/local/bin/longhorn"),
            (ENGINE_IMAGE_B, "longhornio/longhorn-engine:v1.13.0", "longhorn-b", "/usr/local/bin/longhorn"),
            (IM_IMAGE, "longhornio/longhorn-instance-manager:v1.13.0", "longhorn-instance-manager", "/usr/local/bin/longhorn-instance-manager"),
        ]
        for tag, base_img, src_bin, dst_path in linux_specs:
            ctx = work / ("ctx-linux-" + tag.split(":")[-1] + "-" + src_bin)
            ctx.mkdir(parents=True, exist_ok=True)
            shutil.copy2(bins / src_bin, ctx / src_bin)
            (ctx / "Dockerfile").write_text(f"FROM {base_img}\nCOPY --chmod=0755 {src_bin} {dst_path}\n")
            run(["docker", "build", "--platform", "linux/amd64", "-t", tag, str(ctx)])

        linux_images = [MANAGER_IMAGE, ENGINE_IMAGE_A, ENGINE_IMAGE_B, IM_IMAGE, *LINUX_SIDECARS]
        run(["docker", "save", "-o", str(stage / "linux-longhorn.tar"), *linux_images])

        # 3. Build Windows WCOW candidate OCI archives via BuildKit
        win_archives: list[tuple[Path, str]] = []

        def build_win_oci(name: str, tag: str, dockerfile_path: Path, bin_map: dict[str, Path]) -> None:
            wctx = work / f"wctx-{name}"
            (wctx / "bin").mkdir(parents=True, exist_ok=True)
            for rel_dst, src_file in bin_map.items():
                shutil.copy2(src_file, wctx / rel_dst)
            out_tar = oci_dir / f"{name}.tar"
            run(
                [
                    "docker", "buildx", "build",
                    "--builder", args.builder,
                    "--platform", "windows/amd64",
                    "--provenance=false",
                    "--sbom=false",
                    "--build-arg", "WINDOWS_BASE_TAG=ltsc2022",
                    "--output", f"type=oci,dest={out_tar}",
                    "-t", tag,
                    "-f", str(dockerfile_path),
                    str(wctx),
                ]
            )
            win_archives.append((out_tar, tag))

        build_win_oci(
            "manager",
            MANAGER_IMAGE,
            mgr_repo / "Dockerfile.windows",
            {
                "bin/longhorn-manager.exe": bins / "longhorn-manager.exe",
                "bin/longhorn-windows-csi.exe": bins / "longhorn-windows-csi.exe",
            },
        )
        build_win_oci("engine-a", ENGINE_IMAGE_A, eng_repo / "Dockerfile.windows", {"bin/longhorn.exe": bins / "longhorn-a.exe"})
        build_win_oci("engine-b", ENGINE_IMAGE_B, eng_repo / "Dockerfile.windows", {"bin/longhorn.exe": bins / "longhorn-b.exe"})
        build_win_oci("im", IM_IMAGE, im_repo / "Dockerfile.windows", {"bin/longhorn-instance-manager.exe": bins / "longhorn-instance-manager.exe"})
        build_win_oci("csi-proxy-green", CSI_PROXY_GREEN, csip_repo / "Dockerfile.windows", {"bin/csi-proxy.exe": bins / "csi-proxy.exe"})

        red_df = work / "Dockerfile.csi-proxy.red"
        red_df.write_text(
            "FROM mcr.microsoft.com/windows/servercore:ltsc2022\n"
            "COPY bin/csi-proxy.exe C:/usr/local/bin/csi-proxy.exe\n"
            'ENTRYPOINT ["C:\\\\usr\\\\local\\\\bin\\\\csi-proxy.exe"]\n'
        )
        build_win_oci("csi-proxy-red", CSI_PROXY_RED, red_df, {"bin/csi-proxy.exe": bins / "csi-proxy.exe"})

        # Pull Windows Server 2022 (10.0.20348) variant of csi-node-driver-registrar:v2.18.0
        reg_dir = oci_dir / "win-registrar-oci"
        reg_tar = oci_dir / "win-registrar.tar"
        run(["crane", "pull", "--format", "oci", f"{WIN_REGISTRAR}@sha256:8e84b630b242748e2f72940f83068763f980d932690a052933cf2728e9c76bce", str(reg_dir)])
        with tarfile.open(reg_tar, "w") as rt:
            for item in sorted(reg_dir.rglob("*")):
                if item.is_file():
                    rt.add(item, arcname=str(item.relative_to(reg_dir)))
        win_archives.append((reg_tar, WIN_REGISTRAR))

        merge_oci_archives(win_archives, stage / "windows-longhorn.tar")

        # 4. Stage offline Ubuntu 22.04 open-iscsi & nfs-common .debs + manifests
        run(
            [
                "docker", "run", "--rm", "-v", f"{debs}:/debs",
                "ubuntu:22.04", "sh", "-ec",
                "apt-get update && apt-get install -y --download-only -o Dir::Cache::archives=/debs open-iscsi nfs-common && rm -f /debs/lock /debs/partial/* 2>/dev/null || true && rmdir /debs/partial 2>/dev/null || true && chmod -R a+rX /debs",
            ]
        )
        shutil.copy2(lh_repo / "deploy" / "longhorn.yaml", stage / "longhorn.yaml")
        shutil.copy2(lh_repo / "deploy" / "longhorn-windows-v1.yaml", stage / "longhorn-windows-v1.yaml")

        manifest_meta = {
            "managerImage": MANAGER_IMAGE,
            "engineImageA": ENGINE_IMAGE_A,
            "engineImageB": ENGINE_IMAGE_B,
            "instanceManagerImage": IM_IMAGE,
            "csiProxyRedImage": CSI_PROXY_RED,
            "csiProxyGreenImage": CSI_PROXY_GREEN,
            "windowsRegistrarImage": WIN_REGISTRAR,
        }
        (stage / "longhorn-media.json").write_text(json.dumps(manifest_meta, indent=2) + "\n")

        args.output_iso.parent.mkdir(parents=True, exist_ok=True)
        if args.output_iso.exists():
            args.output_iso.unlink()
        run(["xorriso", "-as", "mkisofs", "-V", "LCLH", "-J", "-R", "-o", str(args.output_iso), str(stage)])
        digest = sha256_file(args.output_iso)
        args.output_iso.with_suffix(".iso.sha256").write_text(f"{digest}  {args.output_iso.name}\n")
        print(f"BUILT_ISO={args.output_iso} SHA256={digest}", flush=True)


if __name__ == "__main__":
    main()
