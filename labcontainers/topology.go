package labcontainers

import (
	labv1 "github.com/appmana/labcontainers/api/v1"
	"github.com/srl-labs/containerlab/core"
	"github.com/srl-labs/containerlab/links"
	"github.com/srl-labs/containerlab/types"
)

const (
	LinuxNodeIP   = "192.0.2.10"
	WindowsNodeIP = "192.0.2.20"
	DataSubnet    = "192.0.2.0/24"
	PodCIDR       = "10.244.0.0/16"
	ServiceCIDR   = "10.96.0.0/12"

	LinuxStateDiskName = "k0s-state"
	LinuxDataDiskName  = "lh-linux"
	WindowsReFSDisk    = "lh-refs"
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
