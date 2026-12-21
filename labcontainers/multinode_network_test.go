package labcontainers

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"

	native "github.com/k0sproject/k0s/pkg/apis/k0s/v1beta1"
	"github.com/projectcalico/calico/windows-adapter/pkg/deploy"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// multiNodeClusterConfig is the k0s configuration the multi-node lab's
// controller starts with: the air-gapped image pins, with the networking
// images from the release lock, and production's Calico BGP network without
// encapsulation.
func multiNodeClusterConfig() (*native.ClusterConfig, error) {
	imgSpec := func(repo, digest string) *native.ImageSpec {
		return &native.ImageSpec{Image: repo, Version: "pinned@sha256:" + digest}
	}
	release, err := multiNodeNetworkRelease()
	if err != nil {
		return nil, err
	}
	pins, err := release.K0sImages(true)
	if err != nil {
		return nil, err
	}
	pin := func(i deploy.K0sImage) *native.ImageSpec {
		return &native.ImageSpec{Image: i.Image, Version: i.Version}
	}
	images := &native.ClusterImages{
		DefaultPullPolicy: pins.DefaultPullPolicy,
		Pause:             imgSpec("quay.io/k0sproject/pause", "3fd84d58de3c3c61df545c1597fb76427a014a60778538225776e619214e8e90"),
		CoreDNS:           imgSpec("quay.io/k0sproject/coredns", "0ddab76bb73fd71311482fa40b77c67b7d4f4630b5538fe6702062c797dd08dd"),
		KubeProxy:         pin(pins.KubeProxy),
		Calico: &native.CalicoImageSpec{
			CNI:             pin(pins.Calico.CNI),
			Node:            pin(pins.Calico.Node),
			KubeControllers: pin(pins.Calico.KubeControllers),
			Windows: &native.CalicoWindowsImageSpec{
				CNI:  pin(pins.Calico.Windows.CNI),
				Node: pin(pins.Calico.Windows.Node),
			},
		},
		Windows: &native.WindowsImageSpec{
			Pause:     imgSpec("registry.k8s.io/pause", "fdc4b10480e0e8e97829b075ff7649b4ffadae1c97d35e608212dc526b82d4d0"),
			KubeProxy: pin(pins.Windows.KubeProxy),
		},
	}
	dnsPatch, err := json.Marshal(&corev1.ConfigMap{Data: map[string]string{"Corefile": `.:53 {
    errors
    health
    ready
    kubernetes cluster.local in-addr.arpa ip6.arpa {
        pods insecure
        ttl 30
    }
    prometheus :9153
    cache 30
    reload
    loadbalance
}
`}})
	if err != nil {
		return nil, err
	}
	return &native.ClusterConfig{
		TypeMeta: metav1.TypeMeta{APIVersion: native.ClusterConfigAPIVersion, Kind: native.ClusterConfigKind},
		Spec: &native.ClusterSpec{
			API:               &native.APISpec{Address: LinuxNodeIP, SANs: []string{LinuxNodeIP}},
			Storage:           &native.StorageSpec{Type: native.EtcdStorageType, Etcd: &native.EtcdConfig{PeerAddress: LinuxNodeIP}},
			ControllerManager: &native.ControllerManagerSpec{ExtraArgs: map[string]string{"allocate-node-cidrs": "false"}},
			Images:            images,
			Network: &native.Network{
				Provider:    "calico",
				PodCIDR:     PodCIDR,
				ServiceCIDR: ServiceCIDR,
				Calico: &native.Calico{
					Mode:                  native.CalicoModeBIRD,
					Overlay:               "Never",
					MTU:                   1500,
					IPAutodetectionMethod: "cidr=" + DataSubnet,
				},
				CoreDNS: &native.CoreDNS{
					Patches: native.Patches{{
						Target: native.PatchTarget{Kind: "ConfigMap", Name: "coredns", Namespace: "kube-system"},
						Patch:  native.PatchSpec{Type: native.MergePatchType, Content: string(dnsPatch)},
					}},
				},
			},
		},
	}, nil
}

//go:embed network-release.json
var networkRelease []byte

func multiNodeNetworkRelease() (deploy.Release, error) {
	return deploy.ReadRelease(bytes.NewReader(networkRelease))
}

// multiNodeWindowsCalico is the calico-windows-adapter's Windows BGP
// rendering for the lab's addresses and the release lock's Windows node image.
func multiNodeWindowsCalico() (*deploy.Plan, error) {
	release, err := multiNodeNetworkRelease()
	if err != nil {
		return nil, err
	}
	dns, err := (&native.Network{ServiceCIDR: ServiceCIDR}).DNSAddress(native.PrimaryFamilyIPv4)
	if err != nil {
		return nil, err
	}
	options, err := release.WindowsOptions(deploy.WindowsBGPOptions{
		APIHost: LinuxNodeIP, APIPort: "6443", ServiceCIDR: ServiceCIDR, DNSAddress: dns,
		AutodetectionMethod: "cidr=" + DataSubnet, Offline: true,
	})
	if err != nil {
		return nil, err
	}
	return deploy.NewPlan(options)
}

// multiNodeNetworkIdentity names the cluster network a base checkpoint holds:
// the networking media, the k0s configuration, the Windows Calico manifest
// and the Windows roles installed under it.
func multiNodeNetworkIdentity(mediaSHA256 string) (string, error) {
	cfg, err := multiNodeClusterConfig()
	if err != nil {
		return "", err
	}
	rendered, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	windows, err := multiNodeWindowsCalico()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(mediaSHA256 + "\n" + string(rendered) + "\n" + windows.SHA256() + "\n" + strings.Join(windowsBGPFeatures, ",")))
	return fmt.Sprintf("%x", sum[:12]), nil
}
