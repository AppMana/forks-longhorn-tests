#!/usr/bin/env python3
"""Build an offline ISO (label LCLH) carrying the forks' Longhorn build, the v1.12.2 upgrade source, and E2E/Pytest suite images & fixtures."""

import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import urllib.request


MANAGER_IMAGE = "ghcr.io/appmana/longhorn-manager:lab-2"
ENGINE_IMAGE_A = "ghcr.io/appmana/longhorn-engine:lab-1"
ENGINE_IMAGE_B = "ghcr.io/appmana/longhorn-engine:lab-2"
IM_IMAGE = "ghcr.io/appmana/longhorn-instance-manager:lab-2"
BIM_IMAGE = "ghcr.io/appmana/backing-image-manager:lab-2"
CSI_PROXY_RED = "ghcr.io/appmana/csi-proxy:lab-red"
CSI_PROXY_GREEN = "ghcr.io/appmana/csi-proxy:lab-2"
CSI_PROXY_V112 = "ghcr.io/kubernetes-sigs/sig-windows/csi-proxy:v1.1.2"
CSI_PROXY_V112_WIN2022_DIGEST = "sha256:efdad881b7db4e896a49146db25f7393d814ef504e1b00929a1d779e0b7425f7"
WIN_REGISTRAR = "longhornio/csi-node-driver-registrar:v2.18.1-20261210"
WIN_REGISTRAR_WIN2022_DIGEST = "sha256:cc36d2e70a678e8c98ec8f0ce2440ae9583fdeef058b55a3f0d5a588f8f1d751"
E2E_RUNNER_IMAGE = "longhornio/longhorn-e2e-test:lab"

# Images of the forks' chart (deploy/longhorn-images.txt) that carry the
# Longhorn version and are not imported as upstream sidecars: the lab builds
# the manager, engine, instance manager and backing image manager from the
# forks, and its install runs no longhorn-cli job.
LONGHORN_BUILT_REPOS = (
    "longhornio/longhorn-manager",
    "longhornio/longhorn-engine",
    "longhornio/longhorn-instance-manager",
    "longhornio/backing-image-manager",
    "longhornio/longhorn-cli",
)

LINUX_WORKLOADS = [
    "registry.k8s.io/sig-storage/snapshot-controller:v8.2.0",
    "rustfs/rustfs:1.0.0",
    "longhornio/nfs-backupstore:latest",
    "docker.io/library/alpine:3.20",
    "alpine/git:latest",
    "public.ecr.aws/docker/library/busybox:1.34.1",
    "busybox:1.34.0",
    "ubuntu:22.04",
    "ubuntu:16.04",
    "openeuler/fio:3.41-oe2403sp2",
    "nginx:stable-alpine",
    "litmuschaos/go-runner:3.27.0",
    "nicolaka/netshoot:v0.15",
]

LINUX_V1122_IMAGES = [
    "longhornio/longhorn-manager:v1.12.2",
    "longhornio/longhorn-engine:v1.12.2",
    "longhornio/longhorn-instance-manager:v1.12.2",
    "longhornio/longhorn-share-manager:v1.12.2",
    "longhornio/backing-image-manager:v1.12.2",
    "longhornio/longhorn-ui:v1.12.2",
    "longhornio/support-bundle-kit:v1.0.5",
    "longhornio/csi-attacher:v4.13.0-20261028",
    "longhornio/csi-provisioner:v5.3.0-20261028",
    "longhornio/csi-node-driver-registrar:v2.18.0-20261028",
    "longhornio/csi-resizer:v2.3.0-20261028",
    "longhornio/csi-snapshotter:v8.7.0-20261028",
    "longhornio/livenessprobe:v2.20.0-20261028",
]

PARROT_QCOW2_URL = "https://longhorn-backing-image.s3.dualstack.us-west-1.amazonaws.com/parrot.qcow2"
PARROT_RAW_URL = "https://longhorn-backing-image.s3.dualstack.us-west-1.amazonaws.com/parrot.raw"
# Archive snapshot of the labcontainers/vm-ubuntu:noble image
# (images/ubuntu-single-nic/kernel.env). Host .debs resolve against it so they
# match the packages the VM image was built from.
UBUNTU_ARCHIVE_SNAPSHOT = "20261204T000000Z"


def chart_images(lh_repo: Path) -> dict[str, str]:
    """Repository to tag for every image the forks' chart deploys."""
    images = {}
    for line in (lh_repo / "deploy" / "longhorn-images.txt").read_text(encoding="utf-8").split():
        repo, tag = line.rsplit(":", 1)
        images[repo] = tag
    return images


def run(cmd, cwd=None, env=None):
    merged_env = os.environ.copy()
    merged_env["GOWORK"] = "off"
    if env:
        merged_env.update(env)
    print("+", " ".join(str(x) for x in cmd), flush=True)
    subprocess.run(cmd, cwd=cwd, env=merged_env, check=True)


def go_toolchain(repo: Path) -> str:
    """The Go release a module builds with: its toolchain directive, else its go directive."""
    directives = {}
    for line in (repo / "go.mod").read_text(encoding="utf-8").splitlines():
        fields = line.split()
        if len(fields) == 2 and fields[0] in ("go", "toolchain"):
            directives[fields[0]] = fields[1]
    if "toolchain" in directives:
        return directives["toolchain"]
    return "go" + directives["go"]


def record_go_toolchain(binaries, expected: str, out: Path) -> None:
    """Write each binary's Go release to out; all must be expected.

    sparse-tools' Windows file handling relies on os.RemoveAll deleting with
    POSIX semantics, which the engine's toolchain provides. The native unit
    stage reads this file to check that the binaries it tests and the ones the
    lab runs were built with that release.
    """
    lines = []
    for binary in binaries:
        version = subprocess.check_output(["go", "version", str(binary)], text=True).rsplit(" ", 1)[1].strip()
        if version != expected:
            raise SystemExit(f"{binary.name} was built with {version}, expected {expected}")
        lines.append(f"{binary.name} {version}\n")
    out.write_text("".join(lines), encoding="utf-8")


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def download_cached(url: str, cache_dir: Path, filename: str) -> Path:
    cache_dir.mkdir(parents=True, exist_ok=True)
    dest = cache_dir / filename
    if dest.exists() and dest.stat().st_size > 0:
        return dest
    print(f"+ downloading {url} -> {dest}", flush=True)
    with urllib.request.urlopen(url, timeout=180) as resp, dest.open("wb") as out:
        shutil.copyfileobj(resp, out)
    return dest


def merge_oci_archives(archives: list[tuple[Path, str]], dest_tar: Path) -> None:
    """Merge multiple single-image OCI archives into one deduplicated OCI archive."""
    seen_blobs: set[str] = set()
    manifests: list[dict] = []

    with tarfile.open(dest_tar, "w") as out_tar:
        oci_layout = json.dumps({"imageLayoutVersion": "1.0.0"}).encode()
        info = tarfile.TarInfo("oci-layout")
        info.size = len(oci_layout)
        out_tar.addfile(info, fileobj=io.BytesIO(oci_layout))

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
                    out_tar.addfile(binfo, fileobj=io.BytesIO(data))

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
        out_tar.addfile(iinfo, fileobj=io.BytesIO(index_bytes))


def pull_win_oci_by_digest(oci_dir: Path, name: str, image_ref: str, digest: str) -> tuple[Path, str]:
    sub_dir = oci_dir / f"{name}-oci"
    out_tar = oci_dir / f"{name}.tar"
    repo = image_ref.split(":")[0]
    run(["crane", "pull", "--format", "oci", f"{repo}@{digest}", str(sub_dir)])
    with tarfile.open(out_tar, "w") as rt:
        for item in sorted(sub_dir.rglob("*")):
            if item.is_file():
                rt.add(item, arcname=str(item.relative_to(sub_dir)))
    return out_tar, image_ref


def build_e2e_runner_image(tests_repo: Path, work: Path, cache_dir: Path) -> None:
    ctx = work / "ctx-e2e-runner"
    ctx.mkdir(parents=True, exist_ok=True)
    shutil.copy2(shutil.which("kubectl"), ctx / "kubectl")
    shutil.copy2(shutil.which("helm"), ctx / "helm")
    yq_bin = download_cached(
        "https://github.com/mikefarah/yq/releases/download/v4.44.3/yq_linux_amd64",
        cache_dir,
        "yq_linux_amd64",
    )
    jacksum_jar = download_cached(
        "https://github.com/jonelo/jacksum/releases/download/v3.4.0/jacksum-3.4.0.jar",
        cache_dir,
        "jacksum-3.4.0.jar",
    )
    shutil.copy2(yq_bin, ctx / "yq")
    shutil.copy2(jacksum_jar, ctx / "jacksum.jar")
    shutil.copytree(tests_repo / "e2e", ctx / "e2e")
    shutil.copytree(tests_repo / "pipelines", ctx / "pipelines")
    shutil.copytree(tests_repo / "manager", ctx / "manager")

    (ctx / "Dockerfile").write_text(
        "FROM python:3.12-bookworm\n"
        "ENV DEBIAN_FRONTEND=noninteractive\n"
        "RUN apt-get update && apt-get install -y --no-install-recommends \\\n"
        "    jq curl ca-certificates git nfs-common xfsprogs e2fsprogs cryptsetup-bin dmsetup \\\n"
        "    open-iscsi util-linux gcc python3-dev libc6-dev default-jre-headless openssh-client procps psmisc iproute2 iputils-ping \\\n"
        "    && rm -rf /var/lib/apt/lists/*\n"
        "COPY --chmod=0755 kubectl /usr/local/bin/kubectl\n"
        "COPY --chmod=0755 helm /usr/local/bin/helm\n"
        "COPY --chmod=0755 yq /usr/local/bin/yq\n"
        "COPY jacksum.jar /jacksum.jar\n"
        "COPY e2e /e2e\n"
        "COPY pipelines /e2e/pipelines\n"
        "COPY manager /manager\n"
        "WORKDIR /e2e\n"
        "RUN pip install --no-cache-dir -r /e2e/requirements.txt \\\n"
        "    pytest==7.4.4 pytest-repeat==0.9.3 pytest-order==1.2.0 pytest-rerunfailures==14.0 pandas\n"
        'ENTRYPOINT ["./run.sh"]\n'
    )
    run(["docker", "build", "--platform", "linux/amd64", "-t", E2E_RUNNER_IMAGE, str(ctx)])


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repos-root", type=Path, required=True, help="Directory containing forks-longhorn* repos")
    parser.add_argument("--output-iso", type=Path, required=True, help="Destination path for longhorn-media.iso")
    parser.add_argument("--builder", default="appmana-csi-security", help="Buildx builder for COPY-only WCOW images")
    parser.add_argument("--cache-dir", type=Path, default=Path("/tmp/lh-media-cache"), help="Persistent download cache")
    parser.add_argument("--extra-dir", type=Path, help="Files to place under extra\\ on the ISO; no stage runs them")
    args = parser.parse_args()

    repos = args.repos_root.resolve()
    mgr_repo = repos / "forks-longhorn-manager"
    eng_repo = repos / "forks-longhorn-engine"
    sparse_repo = repos / "forks-sparse-tools"
    im_repo = repos / "forks-longhorn-instance-manager"
    bim_repo = repos / "forks-longhorn-backing-image-manager"
    csip_repo = repos / "forks-csi-proxy"
    lh_repo = repos / "forks-longhorn"
    tests_repo = repos / "forks-longhorn-tests"

    with tempfile.TemporaryDirectory(prefix="lh-media-") as tmp:
        work = Path(tmp)
        stage = work / "iso"
        bins = work / "bins"
        oci_dir = work / "oci"
        debs = stage / "debs"
        bi_dir = stage / "backing-images"
        charts_dir = stage / "charts"
        snap_dir = stage / "csi-snapshotter"
        for d in (stage, bins, oci_dir, debs, bi_dir, charts_dir, snap_dir):
            d.mkdir(parents=True, exist_ok=True)

        images = chart_images(lh_repo)
        version = images["longhornio/longhorn-manager"]
        if any(images[r] != version for r in LONGHORN_BUILT_REPOS):
            raise SystemExit(f"chart images disagree on the Longhorn version: {images}")
        sidecars = [f"{r}:{t}" for r, t in images.items() if r not in LONGHORN_BUILT_REPOS]

        mgr_sha = subprocess.check_output(["git", "-C", str(mgr_repo), "rev-parse", "--short=12", "HEAD"], text=True).strip()
        im_sha = subprocess.check_output(["git", "-C", str(im_repo), "rev-parse", "--short=12", "HEAD"], text=True).strip()
        bim_sha = subprocess.check_output(["git", "-C", str(bim_repo), "rev-parse", "--short=12", "HEAD"], text=True).strip()

        # 1. Build Linux & Windows binaries
        mgr_ldflags = (
            f"-X github.com/longhorn/longhorn-manager/meta.Version={version} "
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
        run(
            ["go", "test", "-mod=vendor", "-c", "-o", str(stage / "replica_windows.test.exe"), "./pkg/replica"],
            cwd=eng_repo,
            env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64"},
        )
        engine_toolchain = go_toolchain(eng_repo)
        run(
            ["go", "test", "-c", "-o", str(stage / "sparse_windows.test.exe"), "./sparse"],
            cwd=sparse_repo,
            env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64", "GOTOOLCHAIN": engine_toolchain},
        )
        run(
            ["go", "test", "-c", "-o", str(stage / "csiproxy_disk_windows.test.exe"), "./pkg/os/disk"],
            cwd=csip_repo,
            env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64", "GOTOOLCHAIN": engine_toolchain},
        )
        run(
            ["go", "test", "-mod=vendor", "-c", "-o", str(stage / "backupstore_windows.test.exe"), "."],
            cwd=repos / "forks-backupstore",
            env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64", "GOTOOLCHAIN": engine_toolchain},
        )

        for out_name, pkg_repo, pkg in (
            ("qcow_windows.test.exe", eng_repo, "./pkg/qcow"),
            ("bim_util_windows.test.exe", bim_repo, "./pkg/util"),
            ("manager_controller_windows.test.exe", mgr_repo, "./controller"),
            ("manager_monitor_windows.test.exe", mgr_repo, "./controller/monitor"),
            ("manager_windowscsi_windows.test.exe", mgr_repo, "./windowscsi"),
            ("im_target_windows.test.exe", im_repo, "./pkg/target/windows"),
            ("commonlibs_ns_windows.test.exe", repos / "forks-go-common-libs", "./ns"),
            ("commonlibs_sys_windows.test.exe", repos / "forks-go-common-libs", "./sys"),
        ):
            run(
                ["go", "test", "-mod=vendor", "-c", "-o", str(stage / out_name), pkg],
                cwd=pkg_repo,
                env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64", "GOTOOLCHAIN": engine_toolchain},
            )

        for suffix, commit_id in (("a", "lab1130a0001"), ("b", "lab1130b0002")):
            eng_ldflags = f"-X main.Version={version} -X main.GitCommit={commit_id}"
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

        im_ldflags = f"-X main.Version={version} -X main.GitCommit={im_sha}"
        run(
            ["go", "build", "-mod=vendor", "-trimpath", "-ldflags", im_ldflags, "-o", str(bins / "longhorn-instance-manager"), "."],
            cwd=im_repo,
            env={"CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": "amd64", "GOTOOLCHAIN": engine_toolchain},
        )
        run(
            ["go", "build", "-mod=vendor", "-trimpath", "-ldflags", im_ldflags, "-o", str(bins / "longhorn-instance-manager.exe"), "."],
            cwd=im_repo,
            env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64", "GOTOOLCHAIN": engine_toolchain},
        )
        run(
            [str(im_repo / "lhstor-driver" / "build.sh"), str(bins / "lhstor-driver")],
            cwd=im_repo,
        )
        run(
            ["cargo", "build", "--release", "--target", "x86_64-pc-windows-gnu", "--manifest-path", str(im_repo / "lh-dataplane-rs" / "Cargo.toml")],
            cwd=im_repo,
        )
        shutil.copy2(
            im_repo / "lh-dataplane-rs" / "target" / "x86_64-pc-windows-gnu" / "release" / "lh-dataplane-rs.exe",
            bins / "lh-dataplane-rs.exe",
        )

        bim_ldflags = f"-X main.Version={version} -X main.GitCommit={bim_sha}"
        run(
            ["go", "build", "-mod=vendor", "-trimpath", "-ldflags", bim_ldflags + " -extldflags -static", "-o", str(bins / "backing-image-manager"), "."],
            cwd=bim_repo,
            env={"CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": "amd64", "GOTOOLCHAIN": engine_toolchain},
        )
        run(
            ["go", "build", "-mod=vendor", "-trimpath", "-ldflags", bim_ldflags, "-o", str(bins / "backing-image-manager.exe"), "."],
            cwd=bim_repo,
            env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64", "GOTOOLCHAIN": engine_toolchain},
        )

        record_go_toolchain(
            [
                stage / "sparse_windows.test.exe",
                stage / "replica_windows.test.exe",
                stage / "qcow_windows.test.exe",
                stage / "bim_util_windows.test.exe",
                stage / "backupstore_windows.test.exe",
                stage / "manager_controller_windows.test.exe",
                stage / "manager_monitor_windows.test.exe",
                stage / "manager_windowscsi_windows.test.exe",
                stage / "im_target_windows.test.exe",
                stage / "csiproxy_disk_windows.test.exe",
                stage / "commonlibs_ns_windows.test.exe",
                stage / "commonlibs_sys_windows.test.exe",
                bins / "longhorn-a.exe",
                bins / "longhorn-b.exe",
                bins / "longhorn-instance-manager.exe",
                bins / "backing-image-manager.exe",
            ],
            engine_toolchain,
            stage / "go-toolchain.txt",
        )
        if args.extra_dir:
            shutil.copytree(args.extra_dir, stage / "extra")

        run(
            ["go", "build", "-trimpath", "-o", str(bins / "csi-proxy.exe"), "./cmd/csi-proxy"],
            cwd=csip_repo,
            env={"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64", "GOTOOLCHAIN": engine_toolchain},
        )

        # 2. Pull & build the chart's Linux images + workload + v1.12.2 + E2E runner images
        base_pulls = [
            f"longhornio/longhorn-manager:{version}",
            f"longhornio/longhorn-engine:{version}",
            f"longhornio/longhorn-instance-manager:{version}",
            f"longhornio/backing-image-manager:{version}",
            *sidecars,
            *LINUX_WORKLOADS,
            *LINUX_V1122_IMAGES,
        ]
        for img in base_pulls:
            run(["docker", "pull", "--platform", "linux/amd64", img])

        linux_specs = [
            (MANAGER_IMAGE, f"longhornio/longhorn-manager:{version}", "longhorn-manager", "/usr/local/sbin/longhorn-manager"),
            (ENGINE_IMAGE_A, f"longhornio/longhorn-engine:{version}", "longhorn-a", "/usr/local/bin/longhorn"),
            (ENGINE_IMAGE_B, f"longhornio/longhorn-engine:{version}", "longhorn-b", "/usr/local/bin/longhorn"),
            (IM_IMAGE, f"longhornio/longhorn-instance-manager:{version}", "longhorn-instance-manager", "/usr/local/bin/longhorn-instance-manager"),
            (BIM_IMAGE, f"longhornio/backing-image-manager:{version}", "backing-image-manager", "/usr/local/bin/backing-image-manager"),
        ]
        for tag, base_img, src_bin, dst_path in linux_specs:
            ctx = work / ("ctx-linux-" + tag.split(":")[-1] + "-" + src_bin)
            ctx.mkdir(parents=True, exist_ok=True)
            shutil.copy2(bins / src_bin, ctx / src_bin)
            (ctx / "Dockerfile").write_text(f"FROM {base_img}\nCOPY --chmod=0755 {src_bin} {dst_path}\n")
            run(["docker", "build", "--platform", "linux/amd64", "-t", tag, str(ctx)])

        build_e2e_runner_image(tests_repo, work, args.cache_dir)

        linux_core_images = [MANAGER_IMAGE, ENGINE_IMAGE_A, ENGINE_IMAGE_B, IM_IMAGE, BIM_IMAGE, *sidecars]
        linux_workload_images = LINUX_WORKLOADS
        run(["docker", "save", "-o", str(stage / "linux-longhorn.tar"), *linux_core_images])
        run(["docker", "save", "-o", str(stage / "linux-workloads.tar"), *linux_workload_images])
        run(["docker", "save", "-o", str(stage / "linux-longhorn-v1122.tar"), *LINUX_V1122_IMAGES])
        run(["docker", "save", "-o", str(stage / "linux-e2e-runner.tar"), E2E_RUNNER_IMAGE])

        # 3. Build Windows WCOW candidate OCI archives + v1.1.2 csi-proxy via BuildKit
        win_archives: list[tuple[Path, str]] = []

        def build_win_oci(name: str, tag: str, dockerfile_path: Path, bin_map: dict[str, Path]) -> None:
            wctx = work / f"wctx-{name}"
            (wctx / "bin").mkdir(parents=True, exist_ok=True)
            for rel_dst, src_file in bin_map.items():
                dst = wctx / rel_dst
                dst.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(src_file, dst)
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
        build_win_oci(
            "im",
            IM_IMAGE,
            im_repo / "Dockerfile.windows",
            {
                "bin/longhorn-instance-manager.exe": bins / "longhorn-instance-manager.exe",
                "bin/lh-dataplane-rs.exe": bins / "lh-dataplane-rs.exe",
                "bin/lhstor-driver/lhstor.sys": bins / "lhstor-driver" / "lhstor.sys",
                "bin/lhstor-driver/lhstor.inf": bins / "lhstor-driver" / "lhstor.inf",
            },
        )
        build_win_oci("bim", BIM_IMAGE, bim_repo / "Dockerfile.windows", {"bin/backing-image-manager.exe": bins / "backing-image-manager.exe"})
        build_win_oci("csi-proxy-green", CSI_PROXY_GREEN, csip_repo / "Dockerfile.windows", {"bin/csi-proxy.exe": bins / "csi-proxy.exe"})

        red_df = work / "Dockerfile.csi-proxy.red"
        red_df.write_text(
            "FROM mcr.microsoft.com/windows/servercore:ltsc2022\n"
            "COPY bin/csi-proxy.exe C:/usr/local/bin/csi-proxy.exe\n"
            'ENTRYPOINT ["C:\\\\usr\\\\local\\\\bin\\\\csi-proxy.exe"]\n'
        )
        build_win_oci("csi-proxy-red", CSI_PROXY_RED, red_df, {"bin/csi-proxy.exe": bins / "csi-proxy.exe"})

        win_archives.append(pull_win_oci_by_digest(oci_dir, "win-registrar", WIN_REGISTRAR, WIN_REGISTRAR_WIN2022_DIGEST))
        win_archives.append(pull_win_oci_by_digest(oci_dir, "csi-proxy-v112", CSI_PROXY_V112, CSI_PROXY_V112_WIN2022_DIGEST))
        merge_oci_archives(win_archives, stage / "windows-longhorn.tar")

        # 4. Stage offline Ubuntu 24.04 .debs (open-iscsi, nfs-common, cryptsetup, dmsetup, xfsprogs, chrony)
        run(
            [
                "docker", "run", "--rm", "-v", f"{debs}:/debs",
                "ubuntu:24.04", "sh", "-ec",
                "apt-get update -o APT::Update::Error-Mode=any && apt-get install -y --no-install-recommends ca-certificates "
                f"&& apt-get update --snapshot {UBUNTU_ARCHIVE_SNAPSHOT} -o APT::Update::Error-Mode=any "
                f"&& apt-get install -y --download-only --snapshot {UBUNTU_ARCHIVE_SNAPSHOT} -o Dir::Cache::archives=/debs "
                "open-iscsi nfs-common cryptsetup cryptsetup-bin dmsetup xfsprogs chrony "
                "&& rm -f /debs/lock /debs/partial/* 2>/dev/null || true && rmdir /debs/partial 2>/dev/null || true && chmod -R a+rX /debs",
            ]
        )

        # 5. Stage BackingImage fixtures, CSI snapshotter CRDs, backupstore manifests, Helm charts, and test sources
        shutil.copy2(download_cached(PARROT_QCOW2_URL, args.cache_dir, "parrot.qcow2"), bi_dir / "parrot.qcow2")
        shutil.copy2(download_cached(PARROT_RAW_URL, args.cache_dir, "parrot.raw"), bi_dir / "parrot.raw")

        snap_clone = work / "csi-snapshotter-repo"
        run(["git", "clone", "--depth=1", "--branch", "v8.2.0", "https://github.com/kubernetes-csi/external-snapshotter.git", str(snap_clone)])
        shutil.copytree(snap_clone / "client" / "config" / "crd", snap_dir / "crd")
        shutil.copytree(snap_clone / "deploy" / "kubernetes" / "snapshot-controller", snap_dir / "snapshot-controller")

        run(["helm", "repo", "add", "longhorn", "https://charts.longhorn.io", "--force-update"])
        run(["helm", "pull", "longhorn/longhorn", "--version", "1.12.2", "--destination", str(charts_dir)])
        shutil.copytree(lh_repo / "chart", charts_dir / f"longhorn-{version.removeprefix('v')}")

        shutil.copy2(lh_repo / "deploy" / "longhorn.yaml", stage / "longhorn.yaml")
        shutil.copy2(lh_repo / "deploy" / "longhorn-windows-v1.yaml", stage / "longhorn-windows-v1.yaml")
        shutil.copy2(lh_repo / "deploy" / "longhorn-windows-v1-values.yaml", stage / "longhorn-windows-v1-values.yaml")
        shutil.copytree(tests_repo / "manager" / "integration" / "deploy" / "backupstores", stage / "backupstores")
        shutil.copytree(tests_repo / "e2e", stage / "e2e")
        shutil.copytree(tests_repo / "manager", stage / "manager")

        manifest_meta = {
            "managerImage": MANAGER_IMAGE,
            "engineImageA": ENGINE_IMAGE_A,
            "engineImageB": ENGINE_IMAGE_B,
            "instanceManagerImage": IM_IMAGE,
            "backingImageManagerImage": BIM_IMAGE,
            "csiProxyRedImage": CSI_PROXY_RED,
            "csiProxyGreenImage": CSI_PROXY_GREEN,
            "csiProxyV112Image": CSI_PROXY_V112,
            "windowsRegistrarImage": WIN_REGISTRAR,
            "e2eRunnerImage": E2E_RUNNER_IMAGE,
            "longhornVersion": version,
            "chartImages": images,
        }
        (stage / "longhorn-media.json").write_text(json.dumps(manifest_meta, indent=2) + "\n")

        args.output_iso.parent.mkdir(parents=True, exist_ok=True)
        if args.output_iso.exists():
            args.output_iso.unlink()
        run(["xorriso", "-as", "mkisofs", "-iso-level", "3", "-V", "LCLH", "-J", "-R", "-o", str(args.output_iso), str(stage)])
        digest = sha256_file(args.output_iso)
        args.output_iso.with_suffix(".iso.sha256").write_text(f"{digest}  {args.output_iso.name}\n")
        print(f"BUILT_ISO={args.output_iso} SHA256={digest}", flush=True)


if __name__ == "__main__":
    main()
