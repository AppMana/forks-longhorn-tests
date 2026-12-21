package labcontainers

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/appmana/labcontainers/pkg/checkpoint"
	native "github.com/k0sproject/k0s/pkg/apis/k0s/v1beta1"
	"github.com/projectcalico/calico/windows-adapter/pkg/deploy"
)

// networkReleasePath is the networking release lock the lab runs: the
// production cluster's Calico, CNI, kube-controllers and Linux/Windows
// kube-proxy images.
const networkReleasePath = "network-release.json"

func readNetworkRelease(t *testing.T) deploy.Release {
	t.Helper()
	f, err := os.Open(networkReleasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	release, err := deploy.ReadRelease(f)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// Production runs Calico in BGP mode without encapsulation, so Windows hosts
// reach Services without kube-proxy's overlay source VIP. The lab must run the
// same dataplane with the same images.
func TestMultiNodeNetworkIsCalicoBGPLikeProduction(t *testing.T) {
	cfg, err := multiNodeClusterConfig()
	if err != nil {
		t.Fatal(err)
	}
	calico := cfg.Spec.Network.Calico
	if calico.Mode != native.CalicoModeBIRD {
		t.Errorf("Calico mode = %q; want %q", calico.Mode, native.CalicoModeBIRD)
	}
	if calico.Overlay != "Never" {
		t.Errorf("Calico overlay = %q; want Never", calico.Overlay)
	}
	want, err := readNetworkRelease(t).K0sImages(true)
	if err != nil {
		t.Fatal(err)
	}
	images := cfg.Spec.Images
	for _, pin := range []struct {
		name string
		got  *native.ImageSpec
		want deploy.K0sImage
	}{
		{"kube-proxy", images.KubeProxy, want.KubeProxy},
		{"Windows kube-proxy", images.Windows.KubeProxy, want.Windows.KubeProxy},
		{"Calico node", images.Calico.Node, want.Calico.Node},
		{"Calico CNI", images.Calico.CNI, want.Calico.CNI},
		{"Calico kube-controllers", images.Calico.KubeControllers, want.Calico.KubeControllers},
		{"Calico Windows node", images.Calico.Windows.Node, want.Calico.Windows.Node},
		{"Calico Windows CNI", images.Calico.Windows.CNI, want.Calico.Windows.CNI},
	} {
		if pin.got == nil || pin.got.Image != pin.want.Image || pin.got.Version != pin.want.Version {
			t.Errorf("%s image = %+v; want %s:%s", pin.name, pin.got, pin.want.Image, pin.want.Version)
		}
	}
	if images.DefaultPullPolicy != want.DefaultPullPolicy {
		t.Errorf("default pull policy = %q; want %q", images.DefaultPullPolicy, want.DefaultPullPolicy)
	}
}

// The Windows Calico resources are the calico-windows-adapter's rendering for
// this lab's addresses and the release lock, the same renderer production's
// GitOps DaemonSet follows: the windows-bgp backend, not stock k0s's VXLAN set.
func TestMultiNodeWindowsCalicoIsAdapterWindowsBGP(t *testing.T) {
	release := readNetworkRelease(t)
	dns, err := (&native.Network{ServiceCIDR: ServiceCIDR}).DNSAddress(native.PrimaryFamilyIPv4)
	if err != nil {
		t.Fatal(err)
	}
	options, err := release.WindowsOptions(deploy.WindowsBGPOptions{
		APIHost: LinuxNodeIP, APIPort: "6443", ServiceCIDR: ServiceCIDR, DNSAddress: dns,
		AutodetectionMethod: "cidr=" + DataSubnet, Offline: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	want, err := deploy.NewPlan(options)
	if err != nil {
		t.Fatal(err)
	}
	got, err := multiNodeWindowsCalico()
	if err != nil {
		t.Fatal(err)
	}
	if got.SHA256() != want.SHA256() {
		t.Errorf("Windows Calico manifest %s is not the adapter's rendering %s:\n%s", got.SHA256(), want.SHA256(), got.Manifest())
	}
	manifest := string(got.Manifest())
	for _, needle := range []string{
		`"CALICO_NETWORKING_BACKEND":"windows-bgp"`,
		`"image":"` + release.CalicoWindowsNode.Reference + `"`,
	} {
		if !strings.Contains(manifest, needle) {
			t.Errorf("Windows Calico manifest lacks %s", needle)
		}
	}
}

// A base checkpoint holds a running cluster network, so one taken on other
// networking media or another network configuration is never restored.
func TestBaseCheckpointKeyedOnNetwork(t *testing.T) {
	vxlan, err := multiNodeNetworkIdentity("media-a")
	if err != nil {
		t.Fatal(err)
	}
	bgp, err := multiNodeNetworkIdentity("media-b")
	if err != nil {
		t.Fatal(err)
	}
	if vxlan == bgp {
		t.Fatal("network identity ignores the networking media")
	}
	nodes := map[string]checkpoint.Node{}
	for _, vm := range allMultiNodeVMs() {
		nodes[vm] = checkpoint.Node{}
	}
	saved := checkpoint.Manifest{Labels: checkpointLabels("base-k0s", vxlan), Nodes: nodes}
	if !checkpointMatches(saved, vxlan) {
		t.Error("checkpoint taken on this network does not match it")
	}
	if checkpointMatches(saved, bgp) {
		t.Error("checkpoint taken on another network matches")
	}
}

// The Windows host Service probe covers TCP, UDP, and the host resolver's
// cluster rule against cluster DNS, and the Service CIDR's first address.
func TestWindowsHostServiceProbeCoversTCPUDPAndResolver(t *testing.T) {
	dns, api, err := clusterServiceIPs()
	if err != nil {
		t.Fatal(err)
	}
	if dns != "10.96.0.10" || api != "10.96.0.1" {
		t.Fatalf("cluster DNS %s, API Service %s", dns, api)
	}
	script := windowsServiceProbeScript(dns, api)
	for _, needle := range []string{
		"ConnectAsync('10.96.0.10', 53)",
		"-Server '10.96.0.10' -DnsOnly -NoHostsFile -QuickTimeout",
		"-Server '10.96.0.10' -DnsOnly -NoHostsFile -TcpOnly",
		"Resolve-DnsName -Name 'kube-dns.kube-system.svc.cluster.local' -Type A -DnsOnly -NoHostsFile)",
	} {
		if !strings.Contains(script, needle) {
			t.Errorf("probe lacks %s", needle)
		}
	}
}

// Windows workers install the roles production installs, Hyper-V included:
// differencing VHDX volumes need its vhdmp and vmms path.
func TestWindowsWorkersInstallProductionRoles(t *testing.T) {
	for _, role := range []string{"Containers", "Hyper-V", "Hyper-V-PowerShell", "RemoteAccess", "RSAT-RemoteAccess-PowerShell", "Routing"} {
		if !slices.Contains(windowsBGPFeatures, role) {
			t.Errorf("Windows workers do not install %s", role)
		}
	}
	for _, needle := range []string{"New-VHD", "-Differencing", "Mount-VHD", "vmms"} {
		if !strings.Contains(windowsHyperVScript, needle) {
			t.Errorf("Hyper-V check lacks %s", needle)
		}
	}
}
