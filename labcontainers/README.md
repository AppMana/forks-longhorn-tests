# Mixed-OS Labcontainers Qualification Harness

Automated air-gapped KVM qualification harness for Longhorn on mixed Linux + Windows Server 2022 Kubernetes clusters using [`github.com/appmana/labcontainers`](https://github.com/appmana/labcontainers).

## Topology

`LonghornMultiNodeTopology` provisions an isolated 5-VM + 1-switch L2 topology with zero external network access (`NetworkMode: none`):

| Node | OS | IP | Storage / Labels |
| --- | --- | --- | --- |
| `linux-1` | Ubuntu 22.04 | `192.0.2.10` | k0s control-plane + worker, `ext4`, `/var/lib/longhorn`, `/var/lib/longhorn-extra` |
| `linux-2` | Ubuntu 22.04 | `192.0.2.11` | k0s worker, `ext4`, `/var/lib/longhorn`, `/var/lib/longhorn-extra` |
| `linux-3` | Ubuntu 22.04 | `192.0.2.12` | k0s worker, `ext4`, `/var/lib/longhorn`, `/var/lib/longhorn-extra` |
| `windows-1` | Windows Server 2022 | `192.0.2.20` | k0s worker, containerd 2.x, `ntfs` (`C:\var\lib\longhorn`), `R:\longhorn` |
| `windows-2` | Windows Server 2022 | `192.0.2.21` | k0s worker, containerd 2.x, `refs` (`C:\var\lib\longhorn`, `R:\longhorn`) |

Two disk checkpoints (`base-k0s` and `lh-1130-ready`) are captured automatically so every test phase starts from a clean, deterministic cluster state.

## Automated Execution

Run the full qualification pipeline (static contracts, media build, 5-node provisioning + checkpoints, Robot E2E suites, Pytest manager integration suites, Windows V1 extended lifecycle/chaos matrix, and live `v1.12.2 -> v1.13.0` upgrade):

```shell
make qualify-all \
  LABCONTAINERS_LABD=/path/to/labd \
  LABCONTAINERS_VM_IMAGE=labcontainers/vm-ubuntu:jammy \
  LABCONTAINERS_WINDOWS_IMAGE=labcontainers/windows-server-2022:latest \
  LABCONTAINERS_CALICO_MEDIA=/path/to/qualification.iso \
  LABCONTAINERS_WINDOWS_RUNTIME_INPUTS=/path/to/runtime-inputs.json
```

Individual reproducible stages:

- `make test-contracts` — Static topology, manifest pinning, CSI-Proxy HostProcess, firewall, and mixed-OS controller contract tests.
- `make media` — Build the offline `longhorn-media.iso` from local Longhorn source checkouts (`package_media.py`).
- `make provision` — Boot the 5-VM cluster, save `base-k0s`, deploy Longhorn `v1.13.0` + Windows V1 + S3/NFS/Snapshotter/Runner infrastructure, and save `lh-1130-ready`.
- `make test-robot` — Restore `lh-1130-ready` and run Longhorn Robot Framework E2E suites (`test_windows_v1` under `full` and `linux-mixed-replicas`, plus core upstream Linux regression and HA suites with untainted Windows nodes active).
- `make test-pytest` — Restore `lh-1130-ready` and run Longhorn Manager `pytest` integration tests.
- `make test-windows-extended` — Restore `lh-1130-ready` and run BackingImage coexistence, Windows NTFS snapshot create/purge/revert, S3 backup/restore, CSI PVC cloning, `kubectl drain` failover, and abrupt KVM `Crash()` recovery.
- `make test-upgrade` — Restore `base-k0s`, install Longhorn `v1.12.2` with continuous-I/O RWO, RWX, single-replica, BackingImage, and extra-disk workloads, live-upgrade to `v1.13.0` + Windows V1, and verify zero I/O errors, automatic live engine upgrade, and post-upgrade Windows NTFS/ReFS volumes.
- `make clean-session` — Destroy the kept Labcontainers session and remove temporary containers.
