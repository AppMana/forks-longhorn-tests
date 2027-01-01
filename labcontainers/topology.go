package labcontainers

import (
	labv1 "github.com/appmana/labcontainers/api/v1"
	"github.com/srl-labs/containerlab/core"
	"github.com/srl-labs/containerlab/links"
	"github.com/srl-labs/containerlab/types"
)

const (
	LinuxNodeIP    = "192.0.2.10"
	LinuxNode2IP   = "192.0.2.11"
	LinuxNode3IP   = "192.0.2.12"
	LinuxNode4IP   = "192.0.2.13"
	WindowsNodeIP  = "192.0.2.20"
	WindowsNode2IP = "192.0.2.21"
	DataSubnet     = "192.0.2.0/24"
	PodCIDR        = "10.244.0.0/16"
	ServiceCIDR    = "10.96.0.0/12"

	LinuxStateDiskName = "k0s-state"
	LinuxDataDiskName  = "lh-linux"
	LinuxExtraDiskName = "lh-extra"
	WindowsReFSDisk    = "lh-refs"
	LinuxBlockDiskName = "lh-block"

	LinuxVMKernelRelease = "7.0.0-44-generic"

	// K0sWindowsKubeletRoot is the kubelet --root-dir k0s gives Windows workers.
	K0sWindowsKubeletRoot = `C:\var\lib\k0s\kubelet`
	// K0sLinuxKubeletRoot is the kubelet --root-dir k0s gives Linux workers.
	K0sLinuxKubeletRoot = "/var/lib/k0s/kubelet"
)

var (
	// linux-1 is the tainted k0s control plane. It hosts the API, the test
	// runner, backup stores and host control, and is never a Longhorn or e2e
	// worker, so tests that drain, taint or reboot workers cannot take down
	// the harness. linux-2..4 are the Linux Longhorn workers.
	MultiNodeLinuxNames = []string{"linux-1", "linux-2", "linux-3", "linux-4"}
	LinuxWorkerNames    = []string{"linux-2", "linux-3", "linux-4"}
	// PytestRunnerNode hosts the manager integration runner. Those tests use
	// the runner's own node as a Longhorn node, so it must be a worker.
	PytestRunnerNode = "linux-2"
	RobotRunnerPod   = "longhorn-test-runner"
	// MultiNodeTopologyRevision labels checkpoints; change it whenever the
	// node layout or base cluster shape changes.
	MultiNodeTopologyRevision = "control-plane-linux-1-workers-linux-2-4-8vcpu-v2-block-noble-k7.0.0-44-ntfs-datapath-chrony-utc-72g-winbi-lhstor"
	PytestRunnerPod           = "longhorn-pytest-runner"
	MultiNodeWindowsNames     = []string{"windows-1", "windows-2"}
	MultiNodeIPs              = map[string]string{
		"linux-1":   LinuxNodeIP,
		"linux-2":   LinuxNode2IP,
		"linux-3":   LinuxNode3IP,
		"linux-4":   LinuxNode4IP,
		"windows-1": WindowsNodeIP,
		"windows-2": WindowsNode2IP,
	}
)

// LonghornLabTopology builds an isolated two-node mixed-OS topology with zero
// implicit management or external networks and one declared L2 data link.
func LonghornLabTopology(linuxImage, windowsImage, qualISO, longhornISO string) *core.Config {
	binds := []string{}
	linuxQEMUArgs := "-drive file=/qualification.iso,format=raw,if=none,id=qualiso,readonly=on -device virtio-blk-pci,drive=qualiso,serial=lc-qualiso -drive file=/longhorn.iso,format=raw,if=none,id=lhiso,readonly=on -device virtio-blk-pci,drive=lhiso,serial=lc-lhiso"
	windowsQEMUArgs := "-drive file=/qualification.iso,format=raw,if=ide,index=2,media=cdrom,readonly=on -drive file=/longhorn.iso,format=raw,if=ide,index=3,media=cdrom,readonly=on"
	if qualISO != "" && longhornISO != "" {
		binds = []string{
			qualISO + ":/qualification.iso:ro",
			longhornISO + ":/longhorn.iso:ro",
		}
	}
	vm := func(image, memMB, extraArgs string) *types.NodeDefinition {
		return &types.NodeDefinition{
			Kind:            "generic_vm",
			Image:           image,
			NetworkMode:     "none",
			ImagePullPolicy: "Never",
			Binds:           binds,
			Env: map[string]string{
				"QEMU_MEMORY":          memMB,
				"QEMU_SMP":             "4",
				"QEMU_ADDITIONAL_ARGS": extraArgs,
			},
		}
	}
	return &core.Config{
		Topology: &types.Topology{
			Nodes: map[string]*types.NodeDefinition{
				"linux":   vm(linuxImage, "8192", linuxQEMUArgs),
				"windows": vm(windowsImage, "10240", windowsQEMUArgs),
			},
			Links: []*links.LinkDefinition{
				{Link: &links.LinkBriefRaw{Endpoints: []string{"linux:eth1", "windows:eth1"}}},
			},
		},
	}
}

// LonghornLabNodes declares serial QGA guest control plus dedicated virtio
// storage disks for Linux Longhorn replicas and Windows ReFS volumes.
func LonghornLabNodes() map[string]*labv1.NodeExtension {
	const gib = uint64(1) << 30
	return map[string]*labv1.NodeExtension{
		"linux": {
			Control: "qga",
			Disks: []*labv1.Disk{
				{Name: LinuxStateDiskName, SizeBytes: 24 * gib},
				{Name: LinuxDataDiskName, SizeBytes: 24 * gib},
			},
		},
		"windows": {
			Control: "qga",
			Disks: []*labv1.Disk{
				{Name: WindowsReFSDisk, SizeBytes: 24 * gib},
			},
		},
	}
}

// LonghornMultiNodeTopology builds an isolated 5-VM mixed-OS cluster
// (3 Ubuntu 24.04 nodes + 2 Windows Server 2022 nodes) connected through an
// isolated L2 Alpine bridge node with zero external network access.
func LonghornMultiNodeTopology(linuxImage, windowsImage, switchImage, qualISO, longhornISO string) *core.Config {
	if switchImage == "" {
		switchImage = "alpine:3.20"
	}
	binds := []string{}
	linuxQEMUArgs := "-drive file=/qualification.iso,format=raw,if=none,id=qualiso,readonly=on -device virtio-blk-pci,drive=qualiso,serial=lc-qualiso -drive file=/longhorn.iso,format=raw,if=none,id=lhiso,readonly=on -device virtio-blk-pci,drive=lhiso,serial=lc-lhiso"
	windowsQEMUArgs := "-device virtio-scsi-pci,id=vscsi0 -drive file=/qualification.iso,format=raw,if=none,id=qualiso,readonly=on -device scsi-cd,bus=vscsi0.0,drive=qualiso -drive file=/longhorn.iso,format=raw,if=none,id=lhiso,readonly=on -device scsi-cd,bus=vscsi0.0,drive=lhiso"
	if qualISO != "" && longhornISO != "" {
		binds = []string{
			qualISO + ":/qualification.iso:ro",
			longhornISO + ":/longhorn.iso:ro",
		}
	}
	vm := func(image, memMB, smp, extraArgs string) *types.NodeDefinition {
		return &types.NodeDefinition{
			Kind:            "generic_vm",
			Image:           image,
			NetworkMode:     "none",
			ImagePullPolicy: "Never",
			Binds:           binds,
			Env: map[string]string{
				"QEMU_MEMORY":          memMB,
				"QEMU_SMP":             smp,
				"QEMU_ADDITIONAL_ARGS": extraArgs,
			},
		}
	}
	return &core.Config{
		Topology: &types.Topology{
			Nodes: map[string]*types.NodeDefinition{
				"switch": {
					Kind:            "linux",
					Image:           switchImage,
					NetworkMode:     "none",
					ImagePullPolicy: "Never",
				},
				"linux-1":   vm(linuxImage, "8192", "8", linuxQEMUArgs+" -uuid 00000000-0000-4000-8000-000000000011"),
				"linux-2":   vm(linuxImage, "6144", "8", linuxQEMUArgs+" -uuid 00000000-0000-4000-8000-000000000012"),
				"linux-3":   vm(linuxImage, "6144", "8", linuxQEMUArgs+" -uuid 00000000-0000-4000-8000-000000000013"),
				"linux-4":   vm(linuxImage, "6144", "8", linuxQEMUArgs+" -uuid 00000000-0000-4000-8000-000000000014"),
				"windows-1": vm(windowsImage, "12288", "8", windowsQEMUArgs+" -uuid 00000000-0000-4000-8000-000000000021"),
				"windows-2": vm(windowsImage, "12288", "8", windowsQEMUArgs+" -uuid 00000000-0000-4000-8000-000000000022"),
			},
			Links: []*links.LinkDefinition{
				{Link: &links.LinkBriefRaw{Endpoints: []string{"linux-1:eth1", "switch:eth1"}}},
				{Link: &links.LinkBriefRaw{Endpoints: []string{"linux-2:eth1", "switch:eth2"}}},
				{Link: &links.LinkBriefRaw{Endpoints: []string{"linux-3:eth1", "switch:eth3"}}},
				{Link: &links.LinkBriefRaw{Endpoints: []string{"windows-1:eth1", "switch:eth4"}}},
				{Link: &links.LinkBriefRaw{Endpoints: []string{"windows-2:eth1", "switch:eth5"}}},
				{Link: &links.LinkBriefRaw{Endpoints: []string{"linux-4:eth1", "switch:eth6"}}},
			},
		},
	}
}

// LonghornMultiNodeSpecs declares serial QGA guest control plus dedicated
// virtio storage disks across all 5 Linux and Windows VMs.
func LonghornMultiNodeSpecs() map[string]*labv1.NodeExtension {
	const gib = uint64(1) << 30
	linuxDisks := func(stateGiB uint64) *labv1.NodeExtension {
		return &labv1.NodeExtension{
			Control: "qga",
			Disks: []*labv1.Disk{
				{Name: LinuxStateDiskName, SizeBytes: stateGiB * gib},
				{Name: LinuxDataDiskName, SizeBytes: 72 * gib},
				{Name: LinuxExtraDiskName, SizeBytes: 24 * gib},
			},
		}
	}
	// Longhorn workers also get an unformatted disk for V2 block-type disks.
	linuxWorkerDisks := func(stateGiB uint64) *labv1.NodeExtension {
		n := linuxDisks(stateGiB)
		n.Disks = append(n.Disks, &labv1.Disk{Name: LinuxBlockDiskName, SizeBytes: 12 * gib})
		return n
	}
	windowsDisks := func() *labv1.NodeExtension {
		return &labv1.NodeExtension{
			Control: "qga",
		}
	}
	return map[string]*labv1.NodeExtension{
		"linux-1":   linuxDisks(64),
		"linux-2":   linuxWorkerDisks(48),
		"linux-3":   linuxWorkerDisks(48),
		"linux-4":   linuxWorkerDisks(48),
		"windows-1": windowsDisks(),
		"windows-2": windowsDisks(),
	}
}
