package labcontainers

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// windowsBGPFeatures are the Windows roles production installs on a worker:
// the container runtime and RRAS, which runs the node's BGP speaker.
var windowsBGPFeatures = []string{"Containers", "RemoteAccess", "Routing", "RSAT-RemoteAccess-PowerShell"}

// windowsRRASScript configures RRAS LAN routing as production's worker
// playbook does. Without it confd's Add-BgpRouter and Add-BgpPeer fail, the
// node never advertises its pod block and Linux replies to it are lost.
const windowsRRASScript = `$ErrorActionPreference = 'Stop'
$svc = Get-Service -Name RemoteAccess -ErrorAction SilentlyContinue
if (-not $svc -or $svc.StartType -eq 'Disabled' -or $svc.Status -ne 'Running') {
  Install-RemoteAccess -VpnType RoutingOnly -PassThru -ErrorAction Stop | Out-Null
  if ((Get-Service -Name RemoteAccess).StartType -ne 'Automatic') { Set-Service -Name RemoteAccess -StartupType Automatic }
  if ((Get-Service -Name RemoteAccess).Status -ne 'Running') { Start-Service RemoteAccess }
}
$routing = Get-RemoteAccess
if ($routing.RoutingStatus -ne 'Installed') { throw "RRAS routing status is $($routing.RoutingStatus)" }
$svc = Get-Service -Name RemoteAccess
if ($svc.StartType -ne 'Automatic' -or $svc.Status -ne 'Running') { throw "RemoteAccess is $($svc.StartType)/$($svc.Status)" }
Write-Output 'RRAS_ROUTING_READY'
`

// calicoBGPConfiguration is production's BGPConfiguration with the lab's
// Service CIDR: the node mesh, and every node advertising the Service CIDR,
// which is how Windows hosts learn their route to ClusterIPs.
func calicoBGPConfiguration() string {
	return fmt.Sprintf(`apiVersion: crd.projectcalico.org/v1
kind: BGPConfiguration
metadata:
  name: default
spec:
  asNumber: 65414
  logSeverityScreen: Error
  nodeToNodeMeshEnabled: true
  serviceClusterIPs:
  - cidr: %s
`, ServiceCIDR)
}

// applyCalicoBGP applies the BGPConfiguration and the adapter's Windows
// Calico resources once k0s has installed Calico's CRDs and service account.
func (h *labExecHelper) applyCalicoBGP(ctx context.Context) {
	h.t.Helper()
	plan, err := multiNodeWindowsCalico()
	if err != nil {
		h.t.Fatal(err)
	}
	linux := h.lab.Node("linux-1")
	if err := linux.Put(ctx, "/etc/k0s/calico-bgp-configuration.yaml", 0600, []byte(calicoBGPConfiguration())); err != nil {
		h.t.Fatal(err)
	}
	if err := linux.Put(ctx, "/etc/k0s/calico-windows-bgp.json", 0600, plan.Manifest()); err != nil {
		h.t.Fatal(err)
	}
	h.waitCmd("linux-1", 5*time.Minute, "sh", "-ec", `
k0s kubectl wait --for=condition=Established --timeout=15s crd/bgpconfigurations.crd.projectcalico.org crd/ipamconfigs.crd.projectcalico.org
k0s kubectl -n kube-system get serviceaccount calico-node
`)
	h.run("linux-1", 2*time.Minute, "sh", "-ec", `
k0s kubectl apply --server-side --force-conflicts --field-manager=labcontainers -f /etc/k0s/calico-bgp-configuration.yaml
k0s kubectl apply --server-side --force-conflicts --field-manager=calico-windows-adapter -f /etc/k0s/calico-windows-bgp.json
`)
	h.t.Logf("applied BGPConfiguration and Windows Calico manifest %s", plan.SHA256())
}

// assertNoWindowsSourceVIP fails unless kube-proxy runs on every Windows host
// without an overlay source VIP, which production's BGP dataplane does not use.
func (h *labExecHelper) assertNoWindowsSourceVIP() {
	h.t.Helper()
	for _, wn := range MultiNodeWindowsNames {
		cmdline := string(h.waitCmd(wn, 3*time.Minute, h.psArgs(`$p = @(Get-CimInstance Win32_Process -Filter "Name='kube-proxy.exe'"); if ($p.Count -ne 1) { throw "kube-proxy processes: $($p.Count)" }; $p[0].CommandLine`)...))
		if strings.Contains(cmdline, "source-vip") {
			h.t.Fatalf("%s kube-proxy runs with a source VIP: %s", wn, cmdline)
		}
	}
}
