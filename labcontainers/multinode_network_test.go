package labcontainers

import (
	"encoding/json"

	native "github.com/k0sproject/k0s/pkg/apis/k0s/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// multiNodeClusterConfig is the k0s configuration the multi-node lab's
// controller starts with: the air-gapped image pins and the cluster network.
func multiNodeClusterConfig() (*native.ClusterConfig, error) {
	imgSpec := func(repo, digest string) *native.ImageSpec {
		return &native.ImageSpec{Image: repo, Version: "pinned@sha256:" + digest}
	}
	images := &native.ClusterImages{
		DefaultPullPolicy: "Never",
		Pause:             imgSpec("quay.io/k0sproject/pause", "3fd84d58de3c3c61df545c1597fb76427a014a60778538225776e619214e8e90"),
		CoreDNS:           imgSpec("quay.io/k0sproject/coredns", "0ddab76bb73fd71311482fa40b77c67b7d4f4630b5538fe6702062c797dd08dd"),
		KubeProxy:         imgSpec("quay.io/k0sproject/kube-proxy", "b24d9f8b5e0265ac14fb532856e84af957eae2fb8fd38f8240c42b76e76e09a7"),
		Calico: &native.CalicoImageSpec{
			CNI:             imgSpec("ghcr.io/appmana/cni", "f539bc91040819066dd99c3232beb2c9e8b104456d919f307236bc922c6804c5"),
			Node:            imgSpec("ghcr.io/appmana/node", "d5cba5b8f9c921ead5d11cec4c21651e1349b5ea1e5205acba8bc9ccd2aa7604"),
			KubeControllers: imgSpec("ghcr.io/appmana/kube-controllers", "c3d379638dbcd1b6282a6058427e0ddc9586fdf05908d5d375d4cba9278cbf45"),
			Windows: &native.CalicoWindowsImageSpec{
				CNI:  imgSpec("ghcr.io/appmana/cni", "f539bc91040819066dd99c3232beb2c9e8b104456d919f307236bc922c6804c5"),
				Node: imgSpec("ghcr.io/appmana/node", "d5cba5b8f9c921ead5d11cec4c21651e1349b5ea1e5205acba8bc9ccd2aa7604"),
			},
		},
		Windows: &native.WindowsImageSpec{
			Pause:     imgSpec("registry.k8s.io/pause", "fdc4b10480e0e8e97829b075ff7649b4ffadae1c97d35e608212dc526b82d4d0"),
			KubeProxy: imgSpec("ghcr.io/appmana/kube-proxy", "84c4b084361e9ba3e41cb0bd32608bb9dea0b508bd6ae2e6aedc53476debdea6"),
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
					Mode:                  native.CalicoModeVXLAN,
					Overlay:               "Always",
					MTU:                   1450,
					VxlanVNI:              4096,
					VxlanPort:             4789,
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
