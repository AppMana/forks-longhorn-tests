package labcontainers

import (
	"fmt"
	"net/netip"
	"strings"
	"time"

	native "github.com/k0sproject/k0s/pkg/apis/k0s/v1beta1"
)

// windowsServiceProbeScript checks, from a Windows host, a ClusterIP whose
// endpoints run on other nodes: a TCP connection to the cluster DNS service,
// a UDP and a TCP query to it, and a cluster name through the host resolver's
// .cluster.local rule, which hostNetwork Longhorn pods use.
func windowsServiceProbeScript(dns, apiServiceIP string) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$tcp = New-Object System.Net.Sockets.TcpClient
try {
  if (-not $tcp.ConnectAsync('%[1]s', 53).Wait(5000)) { throw 'TCP %[1]s:53 timed out' }
} finally { $tcp.Close() }
$udp = @(Resolve-DnsName -Name 'kubernetes.default.svc.cluster.local' -Type A -Server '%[1]s' -DnsOnly -NoHostsFile -QuickTimeout)
if (@($udp | Where-Object IPAddress -eq '%[2]s').Count -ne 1) { throw "UDP query to %[1]s answered $($udp | Out-String)" }
$overTCP = @(Resolve-DnsName -Name 'kubernetes.default.svc.cluster.local' -Type A -Server '%[1]s' -DnsOnly -NoHostsFile -TcpOnly)
if (@($overTCP | Where-Object IPAddress -eq '%[2]s').Count -ne 1) { throw "TCP query to %[1]s answered $($overTCP | Out-String)" }
$name = @(Resolve-DnsName -Name 'kube-dns.kube-system.svc.cluster.local' -Type A -DnsOnly -NoHostsFile)
if (@($name | Where-Object IPAddress -eq '%[1]s').Count -ne 1) { throw "host resolver answered $($name | Out-String)" }
Write-Output 'WINDOWS_HOST_SERVICE_REACHABLE'
`, dns, apiServiceIP)
}

func clusterServiceIPs() (dns, apiServiceIP string, err error) {
	dns, err = (&native.Network{ServiceCIDR: ServiceCIDR}).DNSAddress(native.PrimaryFamilyIPv4)
	if err != nil {
		return "", "", err
	}
	prefix, err := netip.ParsePrefix(ServiceCIDR)
	if err != nil {
		return "", "", err
	}
	return dns, prefix.Masked().Addr().Next().String(), nil
}

// probeWindowsHostServices fails unless every Windows host reaches cluster
// DNS while all of its endpoints are on other nodes.
func (h *labExecHelper) probeWindowsHostServices() {
	h.t.Helper()
	dns, apiServiceIP, err := clusterServiceIPs()
	if err != nil {
		h.t.Fatal(err)
	}
	nodes := strings.Fields(string(h.waitCmd("linux-1", 2*time.Minute, "sh", "-ec", `
nodes=$(k0s kubectl -n kube-system get endpointslices -l kubernetes.io/service-name=kube-dns -o jsonpath='{range .items[*].endpoints[*]}{.nodeName}{"\n"}{end}')
test -n "$nodes"
echo "$nodes"
`)))
	for _, wn := range MultiNodeWindowsNames {
		for _, node := range nodes {
			if node == wn {
				h.t.Fatalf("kube-dns has an endpoint on %s; the probe needs endpoints only on other nodes: %v", wn, nodes)
			}
		}
		deadline := time.Now().Add(3 * time.Minute)
		for {
			r := h.execRaw(wn, time.Minute, h.psArgs(windowsServiceProbeScript(dns, apiServiceIP))...)
			if r.GetExitCode() == 0 && strings.Contains(string(r.GetStdout()), "WINDOWS_HOST_SERVICE_REACHABLE") {
				h.t.Logf("%s reaches kube-dns %s (endpoints on %v) over TCP and UDP and resolves cluster names", wn, dns, nodes)
				break
			}
			if time.Now().After(deadline) {
				h.t.Fatalf("%s cannot reach kube-dns %s, whose endpoints are on %v:\nstdout=%s\nstderr=%s", wn, dns, nodes, r.GetStdout(), r.GetStderr())
			}
			time.Sleep(5 * time.Second)
		}
	}
}
