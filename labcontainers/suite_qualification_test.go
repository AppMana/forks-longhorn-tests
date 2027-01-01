package labcontainers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	labv1 "github.com/appmana/labcontainers/api/v1"
	"github.com/appmana/labcontainers/pkg/checkpoint"
	"github.com/appmana/labcontainers/pkg/client"
	runtimeimages "github.com/appmana/labcontainers/pkg/containerd"
	clab "github.com/appmana/labcontainers/pkg/containerlab"
	k0s "github.com/appmana/labcontainers/pkg/kubernetes/k0s"
	winprovision "github.com/appmana/labcontainers/pkg/windows"
	native "github.com/k0sproject/k0s/pkg/apis/k0s/v1beta1"
)

type multiNodeMediaMetadata struct {
	ManagerImage             string `json:"managerImage"`
	EngineImageA             string `json:"engineImageA"`
	EngineImageB             string `json:"engineImageB"`
	InstanceManagerImage     string `json:"instanceManagerImage"`
	BackingImageManagerImage string `json:"backingImageManagerImage"`
	CSIProxyRedImage         string `json:"csiProxyRedImage"`
	CSIProxyGreenImage       string `json:"csiProxyGreenImage"`
	CSIProxyV112Image        string `json:"csiProxyV112Image"`
	WindowsRegistrarImage    string `json:"windowsRegistrarImage"`
	E2ERunnerImage           string `json:"e2eRunnerImage"`
	// LonghornVersion is the version of the forks' chart, whose upstream
	// manager, engine and instance manager images the lab images replace.
	LonghornVersion string `json:"longhornVersion"`
	// ChartImages maps each image repository the forks' chart deploys to
	// its tag.
	ChartImages map[string]string `json:"chartImages"`
}

type savedMultiNodeSession struct {
	Socket              string                 `json:"socket"`
	StateDir            string                 `json:"stateDir"`
	SessionID           string                 `json:"sessionId"`
	BaseCheckpointDir   string                 `json:"baseCheckpointDir"`
	LH1130CheckpointDir string                 `json:"lh1130CheckpointDir"`
	Media               multiNodeMediaMetadata `json:"media"`
	Ready               bool                   `json:"ready"`
}

func multiNodeSessionFile(stateDir string) string {
	return filepath.Join(filepath.Clean(stateDir), "multinode-session.json")
}

func writeMultiNodeSession(t *testing.T, meta savedMultiNodeSession) {
	t.Helper()
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(multiNodeSessionFile(meta.StateDir), raw, 0644); err != nil {
		t.Fatal(err)
	}
}

func allMultiNodeVMs() []string {
	return []string{"linux-1", "linux-2", "linux-3", "linux-4", "windows-1", "windows-2"}
}

type labExecHelper struct {
	t   *testing.T
	ctx context.Context
	c   *client.Client
	lab *client.Session
}

// forT returns a helper bound to t, so a failing subtest stops only itself.
func (h *labExecHelper) forT(t *testing.T) *labExecHelper {
	return &labExecHelper{t: t, ctx: h.ctx, c: h.c, lab: h.lab}
}

func (h *labExecHelper) psArgs(script string) []string {
	return []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference='Stop'; " + script}
}

func (h *labExecHelper) execRaw(nodeName string, timeout time.Duration, args ...string) *labv1.ExecResponse {
	h.t.Helper()
	ectx, done := context.WithTimeout(h.ctx, timeout+10*time.Second)
	defer done()
	r, err := h.c.RPC().Exec(ectx, &labv1.ExecRequest{
		Node:          h.lab.Node(nodeName).Ref(),
		Argv:          args,
		TimeoutMillis: timeout.Milliseconds(),
	})
	if err != nil {
		h.t.Fatalf("serial exec transport (%s): %v", nodeName, err)
	}
	return r
}

func (h *labExecHelper) run(nodeName string, timeout time.Duration, args ...string) []byte {
	h.t.Helper()
	r := h.execRaw(nodeName, timeout, args...)
	if r.ExitCode != 0 {
		h.t.Fatalf("exec on %s failed (exit %d) argv=%v:\nstdout=%s\nstderr=%s", nodeName, r.ExitCode, args, r.Stdout, r.Stderr)
	}
	return r.Stdout
}

func (h *labExecHelper) waitCmd(nodeName string, duration time.Duration, args ...string) []byte {
	h.t.Helper()
	deadline := time.Now().Add(duration)
	var last *labv1.ExecResponse
	for time.Now().Before(deadline) {
		last = h.execRaw(nodeName, 30*time.Second, args...)
		if last.ExitCode == 0 {
			return last.Stdout
		}
		time.Sleep(3 * time.Second)
	}
	h.t.Fatalf("timed out waiting on %s for %v:\nstdout=%s\nstderr=%s", nodeName, args, last.GetStdout(), last.GetStderr())
	return nil
}

func (h *labExecHelper) ensureSwitchBridge() {
	h.t.Helper()
	h.run("switch", 30*time.Second, "sh", "-ec", `
ip link show br0 >/dev/null 2>&1 || ip link add br0 type bridge
for i in eth1 eth2 eth3 eth4 eth5 eth6; do
  if ip link show "$i" >/dev/null 2>&1; then
    ip link set "$i" master br0
    ip link set "$i" up
  fi
done
ip link set br0 up
`)
}

func (h *labExecHelper) syncAllClocks() {
	h.t.Helper()
	nodes := append(slices.Clone(MultiNodeLinuxNames), MultiNodeWindowsNames...)
	var wg sync.WaitGroup
	errs := make(chan error, len(nodes))
	for _, node := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.setGuestClock(node, 4*time.Minute); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		h.t.Fatal(err)
	}
	h.waitNodeClocksSynced(nodes, "after start")
}

func (h *labExecHelper) checkpointAllVMs(dir string, labels map[string]string) {
	h.t.Helper()
	vms := allMultiNodeVMs()
	if err := os.RemoveAll(dir); err != nil {
		h.t.Fatalf("clean checkpoint dir %s: %v", dir, err)
	}
	for _, vm := range vms {
		if err := h.lab.Node(vm).PowerOff(h.ctx); err != nil {
			h.t.Fatalf("power off %s before checkpoint: %v", vm, err)
		}
	}
	saved, err := h.lab.Checkpoint(h.ctx, dir, labels, vms...)
	if err != nil {
		h.t.Fatalf("checkpoint %s: %v", dir, err)
	}
	h.t.Logf("saved checkpoint %s (%d MiB across %v)", dir, saved.GetSizeBytes()/(1<<20), saved.GetNodes())
	h.startAllVMs(vms, "after checkpoint")
}

// checkpointLabels tags a checkpoint with the topology revision and the
// cluster network it was taken from, so a checkpoint from an older node layout
// or another network is never restored.
func checkpointLabels(stage, network string) map[string]string {
	return map[string]string{"stage": stage, "topology": MultiNodeTopologyRevision, "network": network}
}

func checkpointMatches(m checkpoint.Manifest, network string) bool {
	return m.Labels["topology"] == MultiNodeTopologyRevision && m.Labels["network"] == network &&
		slices.Equal(m.NodeNames(), slices.Sorted(slices.Values(allMultiNodeVMs())))
}

func (h *labExecHelper) restoreAllVMs(dir string) {
	h.t.Helper()
	vms := allMultiNodeVMs()
	for _, vm := range vms {
		if err := h.lab.Node(vm).PowerOff(h.ctx); err != nil {
			h.t.Fatalf("power off %s before restore: %v", vm, err)
		}
	}
	if _, err := h.lab.Restore(h.ctx, dir, vms...); err != nil {
		h.t.Fatalf("restore checkpoint %s: %v", dir, err)
	}
	h.startAllVMs(vms, "after restore")
}

// windowsAgentBoot bounds how long a Windows guest started after a
// power-off may take to answer on its guest agent channel.
const windowsAgentBoot = 6 * time.Minute

// waitWindowsBootedBeforeQGA keeps the Windows guest-agent virtio-serial
// socket quiet while Windows Server + Hyper-V boots: early connect/timeout
// disconnects on /run/labcontainers-qga.sock during vioserial.sys startup can
// wedge qemu-ga. Once kubelet accepts TCP :10250 on the isolated L2 data plane,
// Windows services (including QEMU-GA) have finished booting.
func (h *labExecHelper) waitWindowsBootedBeforeQGA(wn string, timeout time.Duration) {
	h.t.Helper()
	winIP, ok := MultiNodeIPs[wn]
	if !ok || winIP == "" {
		return
	}
	script := fmt.Sprintf(`python3 -c '
import socket, sys, time
ip = %q
deadline = time.monotonic() + %d
while time.monotonic() < deadline:
    try:
        s = socket.create_connection((ip, 10250), 2)
        s.close()
        time.sleep(3)
        sys.exit(0)
    except OSError:
        time.sleep(3)
sys.exit(1)
'`, winIP, int(timeout.Seconds()))
	r := h.execRaw("linux-1", timeout+15*time.Second, "sh", "-ec", script)
	if r.GetExitCode() != 0 {
		h.t.Logf("warning: %s (%s:10250) did not accept TCP within %v before QGA probe", wn, winIP, timeout)
	}
}

// waitWindowsAgentReady waits for a freshly started Windows VM to finish
// booting its services (:10250) and answer on its QGA virtio-serial channel.
// If launch.py's bootstrap_spin races with vioserial.sys PnP startup after a
// hard power-off and leaves qemu-ga stuck in an IRP, power-cycling the VM
// clears the PCI/virtio-serial state cleanly.
var switchBridgeMu sync.Mutex

// prepareWindowsForQGARetry uses an already-running HostProcess pod on vm (when
// kubelet :10250 is up) to disable Windows Recovery Environment (WinRE)
// Automatic Repair before a hard power-cycle—otherwise two consecutive hard
// power-offs cause bootmgr to enter WinRE's interactive recovery screen—and
// attempts an in-place QEMU-GA service restart first.
func (h *labExecHelper) prepareWindowsForQGARetry(vm string) {
	script := fmt.Sprintf(`P=$(k0s kubectl get pods -A --field-selector spec.nodeName=%s,status.phase=Running -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}' | grep -E '/(longhorn-manager-windows|calico-node-windows|kube-proxy-windows)' | head -1)
[ -n "$P" ] || exit 0
k0s kubectl -n "${P%%%%/*}" exec "${P#*/}" -- cmd.exe /c "bcdedit /set {default} recoveryenabled No & bcdedit /set {default} bootstatuspolicy IgnoreAllFailures" >/dev/null 2>&1 || true
k0s kubectl -n "${P%%%%/*}" exec "${P#*/}" -- powershell.exe -NoProfile -NonInteractive -Command "Restart-Service QEMU-GA -Force -ErrorAction SilentlyContinue" >/dev/null 2>&1 || true
`, vm)
	_ = h.execRaw(MultiNodeLinuxNames[0], 25*time.Second, "bash", "-c", script)
}

func (h *labExecHelper) disableWindowsBootRecovery() {
	h.t.Helper()
	for _, wn := range MultiNodeWindowsNames {
		_ = h.execRaw(wn, 30*time.Second, "cmd.exe", "/c", "bcdedit /set {default} recoveryenabled No & bcdedit /set {default} bootstatuspolicy IgnoreAllFailures")
	}
}

func (h *labExecHelper) waitWindowsAgentReady(vm, when string) error {
	h.t.Helper()
	const maxAttempts = 4
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		h.waitWindowsBootedBeforeQGA(vm, windowsAgentBoot)
		deadline := time.Now().Add(35 * time.Second)
		for time.Now().Before(deadline) {
			if r := h.execRaw(vm, 15*time.Second, "cmd.exe", "/c", "ver"); r.GetExitCode() == 0 {
				return nil
			}
			time.Sleep(3 * time.Second)
		}
		h.prepareWindowsForQGARetry(vm)
		if r := h.execRaw(vm, 15*time.Second, "cmd.exe", "/c", "ver"); r.GetExitCode() == 0 {
			return nil
		}
		if attempt == maxAttempts {
			break
		}
		h.t.Logf("warning: %s guest agent silent after boot (%s, attempt %d/%d); power-cycling %s to clear vioserial race", vm, when, attempt, maxAttempts, vm)
		if err := h.lab.Node(vm).PowerOff(h.ctx); err != nil {
			return fmt.Errorf("power off %s on QGA retry %d: %w", vm, attempt, err)
		}
		if err := h.lab.Node(vm).Start(h.ctx); err != nil {
			return fmt.Errorf("start %s on QGA retry %d: %w", vm, attempt, err)
		}
		switchBridgeMu.Lock()
		h.ensureSwitchBridge()
		switchBridgeMu.Unlock()
	}
	h.windowsAgentEvidence(vm)
	return fmt.Errorf("%s guest agent silent %s %s", vm, windowsAgentBoot, when)
}

// startAllVMs starts the powered-off VMs and waits for every Windows guest
// agent to answer. A guest whose agent stays silent fails the lab, with the
// container's and the guest's view of the agent channel recorded first.
func (h *labExecHelper) startAllVMs(vms []string, when string) {
	h.t.Helper()
	for _, vm := range vms {
		if err := h.lab.Node(vm).Start(h.ctx); err != nil {
			h.t.Fatalf("start %s %s: %v", vm, when, err)
		}
	}
	h.ensureSwitchBridge()
	if slices.Contains(vms, "linux-1") {
		deadline := time.Now().Add(2 * time.Minute)
		for time.Now().Before(deadline) {
			if r := h.execRaw("linux-1", 15*time.Second, "sh", "-ec", "/usr/local/sbin/lab-net-up.sh"); r.GetExitCode() == 0 {
				break
			}
			time.Sleep(3 * time.Second)
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(vms))
	for _, vm := range vms {
		if !slices.Contains(MultiNodeWindowsNames, vm) {
			continue
		}
		vm := vm
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.waitWindowsAgentReady(vm, when); err != nil {
				errs <- err
				return
			}
			_ = h.execRaw(vm, 30*time.Second, h.psArgs(`$svc = Get-Service k0sworker -ErrorAction SilentlyContinue; if ($svc -and $svc.Status -ne 'Running') { Remove-Item -Force C:\var\lib\k0s\run\*.pid -ErrorAction SilentlyContinue; Start-Service k0sworker }`)...)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		h.t.Fatal(err)
	}
	h.syncAllClocks()
}

// dumpDiagnosticsOnFailure registers a cleanup that, when the test failed,
// writes cluster state from linux-1 under <stateDir>/diagnostics/<test>.
func (h *labExecHelper) dumpDiagnosticsOnFailure(stateDir string) {
	h.t.Cleanup(func() {
		if !h.t.Failed() {
			return
		}
		dctx, done := context.WithTimeout(context.Background(), 3*time.Minute)
		defer done()
		outDir := filepath.Join(filepath.Clean(stateDir), "diagnostics", strings.ReplaceAll(h.t.Name(), "/", "_")+"-"+time.Now().UTC().Format("20060102T150405Z"))
		if err := os.MkdirAll(outDir, 0755); err != nil {
			h.t.Logf("diagnostics dir %s: %v", outDir, err)
			return
		}
		cmds := map[string]string{
			"nodes.txt":               "k0s kubectl get nodes -o wide; k0s kubectl describe nodes",
			"pods.txt":                "k0s kubectl get pods -A -o wide",
			"events.txt":              "k0s kubectl get events -A --sort-by=.lastTimestamp",
			"longhorn-nodes.yaml":     "k0s kubectl -n longhorn-system get nodes.longhorn.io,instancemanagers.longhorn.io,engineimages.longhorn.io -o yaml",
			"longhorn-volumes.txt":    "k0s kubectl -n longhorn-system get volumes.longhorn.io,engines.longhorn.io,replicas.longhorn.io -o wide",
			"longhorn-logs.txt":       "for p in $(k0s kubectl -n longhorn-system get pods --no-headers -o custom-columns=N:.metadata.name | grep -E '^(longhorn-manager|instance-manager|bim-|backing-image-|longhorn-csi-plugin|share-manager)'); do echo \"== $p\"; k0s kubectl -n longhorn-system logs $p --all-containers --timestamps --since=30m --tail=600 2>&1; done",
			"longhorn-resources.yaml": "k0s kubectl -n longhorn-system get volumes.longhorn.io,engines.longhorn.io,replicas.longhorn.io,backingimages.longhorn.io,backingimagemanagers.longhorn.io -o yaml",
			"not-running-pods.txt":    "for p in $(k0s kubectl get pods -A --no-headers | awk '$4 != \"Running\" && $4 != \"Completed\" {print $1\"/\"$2}'); do echo \"== $p\"; k0s kubectl -n ${p%%/*} describe pod ${p#*/} | tail -40; k0s kubectl -n ${p%%/*} logs ${p#*/} --all-containers --tail=80 2>&1; echo \"-- previous\"; k0s kubectl -n ${p%%/*} logs ${p#*/} --all-containers --previous --tail=80 2>&1; done",
		}
		for name, script := range cmds {
			r, err := h.c.RPC().Exec(dctx, &labv1.ExecRequest{
				Node:          h.lab.Node("linux-1").Ref(),
				Argv:          []string{"sh", "-c", script},
				TimeoutMillis: 60000,
			})
			if err != nil {
				h.t.Logf("diagnostics %s: %v", name, err)
				continue
			}
			_ = os.WriteFile(filepath.Join(outDir, name), append(r.GetStdout(), r.GetStderr()...), 0644)
		}
		h.t.Logf("wrote failure diagnostics to %s", outDir)
	})
}

func (h *labExecHelper) reaffirmLinuxNetwork() {
	h.t.Helper()
	for _, ln := range MultiNodeLinuxNames {
		h.run(ln, 30*time.Second, "sh", "-ec", `
if [ "$(readlink -f /etc/localtime 2>/dev/null || true)" != "/usr/share/zoneinfo/UTC" ] && [ "$(readlink -f /etc/localtime 2>/dev/null || true)" != "/usr/share/zoneinfo/Etc/UTC" ]; then
  ln -sf /usr/share/zoneinfo/UTC /etc/localtime
  echo Etc/UTC >/etc/timezone
  grep -q '/usr/share/zoneinfo/UTC' /usr/local/sbin/lab-net-up.sh || sed -i '2a ln -sf /usr/share/zoneinfo/UTC /etc/localtime; echo Etc/UTC >/etc/timezone' /usr/local/sbin/lab-net-up.sh
  if systemctl is-active --quiet k0scontroller 2>/dev/null; then
    systemctl restart k0scontroller
  fi
fi
/usr/local/sbin/lab-net-up.sh
`)
	}
}

func (h *labExecHelper) waitAllK8sNodesReady(timeout time.Duration) {
	h.t.Helper()
	h.reaffirmLinuxNetwork()
	h.waitCmd("linux-1", timeout, "sh", "-ec", `
k0s kubectl get --raw=/readyz >/dev/null
bad=0
for n in linux-1 linux-2 linux-3 linux-4 windows-1 windows-2; do
  st=$(k0s kubectl get node "$n" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)
  if [ "$st" != "True" ]; then
    bad=1
    echo "node $n Ready=$st: $(k0s kubectl get node "$n" -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason} {.message}; {end}' 2>&1)" >&2
  fi
done
[ "$bad" = 0 ]
`)
}

// startHostControlPoller bridges inside-VM Labcontainers Host provider requests
// (/run/lc-hostctl/req-*.json on linux-1) to QGA/Labcontainers VM lifecycle ops
// without opening any network escape from the isolated topology.
// hostControlStartScript installs and starts the HTTP endpoint Robot's
// labcontainers host provider calls to power off and reboot VMs.
const hostControlStartScript = `
mkdir -p /run/lc-hostctl
cat >/usr/local/bin/lc-hostctl-httpd.py <<'PY'
#!/usr/bin/env python3
import http.server, json, os, time, uuid

DIR = "/run/lc-hostctl"
os.makedirs(DIR, exist_ok=True)

class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(n).decode("utf-8")
        req_id = uuid.uuid4().hex
        req_file = os.path.join(DIR, f"req-{req_id}.json")
        tmp_file = req_file + ".tmp"
        resp_file = os.path.join(DIR, f"resp-{req_id}.json")
        with open(tmp_file, "w", encoding="utf-8") as f:
            f.write(body)
        os.replace(tmp_file, req_file)
        deadline = time.monotonic() + 280
        while time.monotonic() < deadline:
            if os.path.exists(resp_file):
                with open(resp_file, "rb") as rf:
                    data = rf.read()
                os.remove(resp_file)
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(data)
                return
            time.sleep(0.5)
        self.send_response(504)
        self.end_headers()
        self.wfile.write(b'{"ok":false,"error":"hostctl timeout"}')

http.server.ThreadingHTTPServer(("0.0.0.0", 19555), Handler).serve_forever()
PY
chmod 0755 /usr/local/bin/lc-hostctl-httpd.py
systemctl reset-failed lc-hostctl-httpd.service 2>/dev/null || true
if ! systemctl is-active --quiet lc-hostctl-httpd.service; then
  systemd-run --unit=lc-hostctl-httpd --property=Restart=always /usr/bin/python3 /usr/local/bin/lc-hostctl-httpd.py
fi
for i in $(seq 1 60); do
  if python3 -c 'import socket; socket.create_connection(("127.0.0.1", 19555), 1)' 2>/dev/null; then
    exit 0
  fi
  sleep 0.5
done
systemctl status --no-pager lc-hostctl-httpd.service >&2 || true
echo "host control server is not listening on 19555" >&2
exit 1
`

func (h *labExecHelper) startHostControlPoller() context.CancelFunc {
	h.run("linux-1", 30*time.Second, "sh", "-ec", hostControlStartScript)

	pctx, cancel := context.WithCancel(h.ctx)
	go func() {
		type ctlReq struct {
			Action          string `json:"action"`
			Node            string `json:"node"`
			DowntimeSeconds int    `json:"downtimeSeconds"`
		}
		for {
			select {
			case <-pctx.Done():
				return
			case <-time.After(1500 * time.Millisecond):
			}
			ectx, done := context.WithTimeout(pctx, 10*time.Second)
			r, err := h.c.RPC().Exec(ectx, &labv1.ExecRequest{
				Node:          h.lab.Node("linux-1").Ref(),
				Argv:          []string{"sh", "-ec", `for f in /run/lc-hostctl/req-*.json; do [ -f "$f" ] || exit 0; echo "$f"; cat "$f"; exit 0; done`},
				TimeoutMillis: 8000,
			})
			done()
			if err != nil || r.GetExitCode() != 0 || len(bytes.TrimSpace(r.GetStdout())) == 0 {
				continue
			}
			lines := strings.SplitN(strings.TrimSpace(string(r.GetStdout())), "\n", 2)
			if len(lines) != 2 {
				continue
			}
			reqPath := strings.TrimSpace(lines[0])
			respPath := strings.Replace(reqPath, "/req-", "/resp-", 1)
			_, _ = h.c.RPC().Exec(pctx, &labv1.ExecRequest{
				Node:          h.lab.Node("linux-1").Ref(),
				Argv:          []string{"rm", "-f", reqPath},
				TimeoutMillis: 5000,
			})

			var req ctlReq
			var opErr error
			if err := json.Unmarshal([]byte(lines[1]), &req); err != nil {
				opErr = err
			} else {
				h.t.Logf("hostctl executing action=%s node=%s downtime=%ds", req.Action, req.Node, req.DowntimeSeconds)
				switch req.Action {
				case "power_off":
					opErr = h.lab.Node(req.Node).PowerOff(pctx)
				case "power_on":
					opErr = h.lab.Node(req.Node).Start(pctx)
					if opErr == nil {
						h.ensureSwitchBridge()
						opErr = h.resyncStartedNode(req.Node)
					}
				case "reboot_node":
					opErr = h.lab.Node(req.Node).PowerOff(pctx)
					if opErr == nil {
						if req.DowntimeSeconds > 0 && req.DowntimeSeconds <= 90 {
							time.Sleep(time.Duration(req.DowntimeSeconds) * time.Second)
						}
						opErr = h.lab.Node(req.Node).Start(pctx)
					}
					if opErr == nil {
						h.ensureSwitchBridge()
						opErr = h.resyncStartedNode(req.Node)
					}
				default:
					opErr = fmt.Errorf("unsupported hostctl action %q", req.Action)
				}
			}
			respObj := map[string]any{"ok": opErr == nil}
			if opErr != nil {
				respObj["error"] = opErr.Error()
			}
			respBytes, _ := json.Marshal(respObj)
			_, _ = h.c.RPC().Exec(pctx, &labv1.ExecRequest{
				Node:          h.lab.Node("linux-1").Ref(),
				Argv:          []string{"sh", "-ec", fmt.Sprintf("printf '%%s' %q > %s.tmp && mv %s.tmp %s", string(respBytes), respPath, respPath, respPath)},
				TimeoutMillis: 8000,
			})
		}
	}()
	return cancel
}

// TestProvisionMultiNodeMixedCluster provisions a 5-VM mixed-OS cluster
// (linux-1..3 + windows-1..2), saves a base k0s checkpoint, installs Longhorn
// the forks' Longhorn build + Windows V1 + offline S3/NFS/BackingImage/Snapshotter/E2E-runner
// infrastructure, saves a Longhorn-ready checkpoint, and keeps the session
// alive for rapid multi-suite qualification.
func TestProvisionMultiNodeMixedCluster(t *testing.T) {
	if os.Getenv("LABCONTAINERS_PROVISION_MULTINODE") != "1" {
		t.Skip("set LABCONTAINERS_PROVISION_MULTINODE=1 to provision the 5-node mixed-OS cluster")
	}
	qualISO := os.Getenv("LABCONTAINERS_CALICO_MEDIA")
	longhornISO := os.Getenv("LABCONTAINERS_LONGHORN_MEDIA")
	if qualISO == "" || longhornISO == "" {
		t.Fatal("LABCONTAINERS_CALICO_MEDIA and LABCONTAINERS_LONGHORN_MEDIA are required")
	}
	qualSHA, err := fileSHA256(qualISO, os.Getenv("LABCONTAINERS_CALICO_MEDIA_SHA256"))
	if err != nil {
		t.Fatal(err)
	}
	network, err := multiNodeNetworkIdentity(qualSHA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fileSHA256(longhornISO, os.Getenv("LABCONTAINERS_LONGHORN_MEDIA_SHA256")); err != nil {
		t.Fatal(err)
	}
	linuxImage := os.Getenv("LABCONTAINERS_VM_IMAGE")
	windowsImage := os.Getenv("LABCONTAINERS_WINDOWS_IMAGE")
	runtimeInputsPath := os.Getenv("LABCONTAINERS_WINDOWS_RUNTIME_INPUTS")
	stateDir := os.Getenv("LABCONTAINERS_STATE_DIR")
	if linuxImage == "" || windowsImage == "" || runtimeInputsPath == "" || stateDir == "" {
		t.Fatal("LABCONTAINERS_VM_IMAGE, LABCONTAINERS_WINDOWS_IMAGE, LABCONTAINERS_WINDOWS_RUNTIME_INPUTS, and LABCONTAINERS_STATE_DIR are required")
	}
	stateDir = filepath.Clean(stateDir)
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	socketPath := os.Getenv("LABCONTAINERS_SOCKET")
	if socketPath == "" {
		socketPath = filepath.Join(stateDir, "labd.sock")
		if len(socketPath) > 96 {
			sum := sha256.Sum256([]byte(stateDir))
			socketPath = filepath.Join(os.TempDir(), fmt.Sprintf("lc-lh-%x.sock", sum[:6]))
		}
	}
	resumeID := strings.TrimSpace(os.Getenv("LABCONTAINERS_RESUME_SESSION"))
	if resumeID == "" {
		_ = os.Remove(socketPath)
	}

	rawRuntime, err := os.ReadFile(runtimeInputsPath)
	if err != nil {
		t.Fatal(err)
	}
	var rtSpec runtimeInputSpec
	if err := json.Unmarshal(rawRuntime, &rtSpec); err != nil {
		t.Fatal(err)
	}
	rtTx, err := os.ReadFile(rtSpec.TransactionPath)
	if err != nil {
		t.Fatal(err)
	}
	rtCfg, err := os.ReadFile(rtSpec.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}

	budget := 90 * time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	var (
		c   *client.Client
		lab *client.Session
	)
	if resumeID != "" {
		c, err = client.Dial(ctx, socketPath)
		if err != nil {
			t.Fatalf("dial existing labd %s: %v", socketPath, err)
		}
		t.Cleanup(func() { _ = c.Close() })
		lab, err = c.Resume(ctx, resumeID)
		if err != nil {
			t.Fatalf("resume existing session %s: %v", resumeID, err)
		}
		if err := lab.Keep(ctx, 6*time.Hour); err != nil {
			t.Fatal(err)
		}
		t.Logf("resumed 5-VM mixed-OS lab session=%s socket=%s artifacts=%s", lab.ID(), c.Socket(), lab.Artifacts())
	} else {
		c, err = client.Launch(ctx, client.Options{
			Socket:   socketPath,
			StateDir: filepath.Join(stateDir, "daemon-state"),
			LabdPath: os.Getenv("LABCONTAINERS_LABD"),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })

		topology := LonghornMultiNodeTopology(linuxImage, windowsImage, "alpine:3.20", qualISO, longhornISO)
		source, err := clab.Source(topology)
		if err != nil {
			t.Fatal(err)
		}
		lab, err = c.Start(ctx, &labv1.LabSpec{
			Topology:            source,
			AllowExternalAccess: false,
			Nodes:               LonghornMultiNodeSpecs(),
		}, 6*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if err := lab.Keep(ctx, 6*time.Hour); err != nil {
			t.Fatal(err)
		}
		t.Logf("started 5-VM mixed-OS lab session=%s socket=%s artifacts=%s", lab.ID(), c.Socket(), lab.Artifacts())
	}

	h := &labExecHelper{t: t, ctx: ctx, c: c, lab: lab}
	h.dumpDiagnosticsOnFailure(stateDir)
	h.ensureSwitchBridge()

	baseCheckpointDir := filepath.Join(stateDir, "checkpoints", "base-k0s")
	lh1130CheckpointDir := filepath.Join(stateDir, "checkpoints", "lh-1130-ready")

	// Record the session before provisioning so a failed provision can still
	// be torn down with `make clean-session`; suites require Ready.
	meta := savedMultiNodeSession{
		Socket:              c.Socket(),
		StateDir:            stateDir,
		SessionID:           lab.ID(),
		BaseCheckpointDir:   baseCheckpointDir,
		LH1130CheckpointDir: lh1130CheckpointDir,
	}
	writeMultiNodeSession(t, meta)

	var media multiNodeMediaMetadata
	if resumeID != "" && os.Getenv("LABCONTAINERS_SKIP_BASE_RESTORE") == "1" {
		t.Log("using live resumed 5-VM cluster directly")
		h.waitAllK8sNodesReady(5 * time.Minute)
		rawMedia := h.run("linux-1", 15*time.Second, "cat", "/mnt/longhorn/longhorn-media.json")
		if err := json.Unmarshal(rawMedia, &media); err != nil {
			t.Fatal(err)
		}
	} else if resumeID != "" && os.Getenv("LABCONTAINERS_REFRESH_BASE_CHECKPOINT") == "1" {
		t.Log("refreshing base-k0s checkpoint from resumed live 5-VM cluster")
		h.waitAllK8sNodesReady(5 * time.Minute)
		rawMedia := h.run("linux-1", 15*time.Second, "cat", "/mnt/longhorn/longhorn-media.json")
		if err := json.Unmarshal(rawMedia, &media); err != nil {
			t.Fatal(err)
		}
		h.checkpointAllVMs(baseCheckpointDir, checkpointLabels("base-k0s", network))
		h.waitAllK8sNodesReady(5 * time.Minute)
	} else if m, err := client.ReadCheckpoint(baseCheckpointDir); err == nil && checkpointMatches(m, network) {
		t.Logf("restoring existing base-k0s checkpoint from %s", baseCheckpointDir)
		h.restoreAllVMs(baseCheckpointDir)
		h.waitAllK8sNodesReady(5 * time.Minute)
		rawMedia := h.run("linux-1", 15*time.Second, "cat", "/mnt/longhorn/longhorn-media.json")
		if err := json.Unmarshal(rawMedia, &media); err != nil {
			t.Fatal(err)
		}
	} else if err != nil && !errors.Is(err, checkpoint.ErrNone) && !os.IsNotExist(err) {
		t.Fatalf("inspect base checkpoint %s: %v", baseCheckpointDir, err)
	} else {
		media = provisionColdMultiNodeBaseCluster(t, ctx, h, rtSpec, rtTx, rtCfg)
		t.Log("saving base-k0s checkpoint across all 5 VMs")
		h.checkpointAllVMs(baseCheckpointDir, checkpointLabels("base-k0s", network))
		h.waitAllK8sNodesReady(5 * time.Minute)
	}
	h.probeWindowsHostServices()
	h.assertNoWindowsSourceVIP()
	h.assertWindowsHyperV()

	installLonghornV1130AndTestInfra(t, h, media)
	h.disableWindowsBootRecovery()

	t.Log("saving lh-1130-ready checkpoint across all 5 VMs")
	h.checkpointAllVMs(lh1130CheckpointDir, checkpointLabels("lh-1130-ready", network))
	h.waitAllK8sNodesReady(5 * time.Minute)
	waitLonghornAllNodesAndRunnerReady(t, h)

	meta.Media = media
	meta.Ready = true
	writeMultiNodeSession(t, meta)
	t.Logf("5-node mixed-OS cluster provisioned, checkpointed, and ready: %s", multiNodeSessionFile(stateDir))
}

// linuxBundleImportScript imports the k0s/Calico air-gap bundles itself
// before removing them from /var/lib/k0s/images. k0s imports that directory
// asynchronously after the worker starts; deleting the tars as soon as
// containerd answers lost that race, leaving every Linux node without the
// pinned pause image and kubelet trying to pull it from the network.
// pinnedPauseContentCheck fails when the pinned k0s pause image's content is
// gone: running pods keep working but every new sandbox fails with
// "content digest ... not found". A blanket "ctr content rm" caused this.
const pinnedPauseContentCheck = `
k0s ctr --namespace=k8s.io content get sha256:3fd84d58de3c3c61df545c1597fb76427a014a60778538225776e619214e8e90 >/dev/null \
  || { echo "pinned k0s pause image content missing" >&2; exit 1; }
`

const linuxBundleImportScript = `
for f in /mnt/qualification/linux-*.tar; do
  k0s ctr --namespace=k8s.io images import --platform=linux/amd64 "$f" >/dev/null
done
k0s ctr --namespace=k8s.io images ls -q | grep -q '^quay.io/k0sproject/pause@sha256:3fd84d58de3c3c61df545c1597fb76427a014a60778538225776e619214e8e90$' \
  || { echo "pinned k0s pause image missing after bundle import" >&2; k0s ctr --namespace=k8s.io images ls -q >&2; exit 1; }
rm -f /var/lib/k0s/images/*.tar
`

// linuxBootstrapScript prepares a Linux guest: its disks, the isolated data
// plane network, the media's packages, its time source and k0s.
func linuxBootstrapScript(ln, nodeIP string) string {
	script := fmt.Sprintf(`
set -eu
hostnamectl set-hostname %s
timedatectl set-timezone UTC 2>/dev/null || ln -sf /usr/share/zoneinfo/UTC /etc/localtime
mkfs.ext4 -F /dev/disk/by-id/virtio-lc-%s
mkfs.ext4 -F /dev/disk/by-id/virtio-lc-%s
mkfs.ext4 -F /dev/disk/by-id/virtio-lc-%s
mkdir -p /var/lib/k0s /var/lib/longhorn /var/lib/longhorn-extra /mnt/qualification /mnt/longhorn
cat >>/etc/fstab <<'EOF'
/dev/disk/by-id/virtio-lc-%s /var/lib/k0s ext4 defaults,nofail 0 2
/dev/disk/by-id/virtio-lc-%s /var/lib/longhorn ext4 defaults,nofail 0 2
/dev/disk/by-id/virtio-lc-%s /var/lib/longhorn-extra ext4 defaults,nofail 0 2
/dev/disk/by-label/LCQUAL /mnt/qualification iso9660 ro,nofail 0 0
/dev/disk/by-label/LCLH /mnt/longhorn iso9660 ro,nofail 0 0
EOF
mount -a

cat >/usr/local/sbin/lab-net-up.sh <<'NET'
#!/bin/sh
set -eu
ln -sf /usr/share/zoneinfo/UTC /etc/localtime
echo Etc/UTC >/etc/timezone
iface=$(ls /sys/class/net | grep -vE '^(lo|cali.*|vxlan.*|tunl.*|kube.*|cni.*|flannel.*)$' | head -n1)
ip link set "$iface" up
ip -4 addr replace %s/24 dev "$iface"
ip route replace %s dev "$iface"
ip route replace 169.254.1.1/32 dev "$iface"
sysctl -w net.ipv4.ip_forward=1 >/dev/null || true
modprobe iscsi_tcp || true
modprobe nfs || true
modprobe dm_crypt || true
NET
chmod 0755 /usr/local/sbin/lab-net-up.sh
cat >/etc/systemd/system/lab-net-up.service <<'SVC'
[Unit]
Description=Labcontainers Isolated Data Plane Network
After=systemd-udevd.service local-fs.target systemd-networkd.service cloud-init.service
Before=iscsid.service k0scontroller.service k0sworker.service
Wants=network.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/lab-net-up.sh

[Install]
WantedBy=multi-user.target
SVC
systemctl daemon-reload
systemctl enable --now lab-net-up.service
test -z "$(ip -4 route show default)"

apt-get purge -y systemd-timesyncd
dpkg -i /mnt/longhorn/debs/*.deb || apt-get -f install -y --no-download || true
command -v chronyd >/dev/null
echo "InitiatorName=iqn.2026-12.io.longhorn:%s" >/etc/iscsi/initiatorname.iscsi
systemctl enable --now iscsid open-iscsi 2>/dev/null || systemctl enable --now iscsid
install -m 0755 /mnt/qualification/k0s /usr/local/bin/k0s
mkdir -p /var/lib/k0s/images
cp /mnt/qualification/linux-*.tar /var/lib/k0s/images/
`, ln, LinuxStateDiskName, LinuxDataDiskName, LinuxExtraDiskName,
		LinuxStateDiskName, LinuxDataDiskName, LinuxExtraDiskName,
		nodeIP, ServiceCIDR, ln)
	script += linuxTimeSourceScript(ln)
	if slices.Contains(LinuxWorkerNames, ln) {
		script += linuxV2DataEngineHostScript
	}
	return script
}

func provisionColdMultiNodeBaseCluster(t *testing.T, ctx context.Context, h *labExecHelper, rtSpec runtimeInputSpec, rtTx, rtCfg []byte) multiNodeMediaMetadata {
	t.Helper()
	t.Log("cold-provisioning 3 Ubuntu 24.04 VMs + 2 Windows Server 2022 VMs in parallel")

	// 1. Bootstrap all 3 Linux VMs in parallel (persistent fstab + lab-net-up.service + open-iscsi/nfs/cryptsetup/xfsprogs)
	var linuxWG sync.WaitGroup
	linuxErrs := make(chan error, len(MultiNodeLinuxNames))
	for _, ln := range MultiNodeLinuxNames {
		ln := ln
		nodeIP := MultiNodeIPs[ln]
		linuxWG.Add(1)
		go func() {
			defer linuxWG.Done()
			script := linuxBootstrapScript(ln, nodeIP)

			for attempt := 0; attempt < 40; attempt++ {
				r := h.execRaw(ln, 30*time.Second, "sh", "-ec", "test -b /dev/disk/by-label/LCQUAL && test -b /dev/disk/by-label/LCLH")
				if r.GetExitCode() == 0 {
					break
				}
				time.Sleep(3 * time.Second)
			}
			r := h.execRaw(ln, 4*time.Minute, "sh", "-ec", script)
			if r.GetExitCode() != 0 {
				linuxErrs <- fmt.Errorf("%s bootstrap failed (%d): %s\n%s", ln, r.GetExitCode(), r.GetStdout(), r.GetStderr())
			}
		}()
	}

	// Simultaneously configure ReFS + firewall + Containers feature + containerd 2.x on BOTH Windows VMs!
	winStaged := make(map[string]string, 2)
	var winStageMu sync.Mutex
	var winWG sync.WaitGroup
	winErrs := make(chan error, len(MultiNodeWindowsNames))
	for _, wn := range MultiNodeWindowsNames {
		wn := wn
		winIP := MultiNodeIPs[wn]
		winNode := h.lab.Node(wn)
		winWG.Add(1)
		go func() {
			defer winWG.Done()
			for attempt := 0; attempt < 80; attempt++ {
				r := h.execRaw(wn, 30*time.Second, h.psArgs(`if (!(Get-Volume -FileSystemLabel LCQUAL -ErrorAction SilentlyContinue) -or !(Get-Volume -FileSystemLabel LCLH -ErrorAction SilentlyContinue)) { throw 'ISOs unavailable' }`)...)
				if r.GetExitCode() == 0 {
					break
				}
				time.Sleep(3 * time.Second)
			}
			prepScript := fmt.Sprintf(`
Set-TimeZone -Id UTC
Set-Date -Date ([DateTime]::Parse('%s').ToLocalTime()) | Out-Null
Set-MpPreference -DisableRealtimeMonitoring $true -ErrorAction SilentlyContinue
Set-NetFirewallProfile -Profile Domain,Private,Public -Enabled True
if (!(Get-NetFirewallRule -Name LabQualificationKubelet -ErrorAction SilentlyContinue)) {
  New-NetFirewallRule -Name LabQualificationKubelet -DisplayName LabQualificationKubelet -Direction Inbound -Action Allow -Protocol TCP -LocalPort 10250 -RemoteAddress %s | Out-Null
}
Set-Service -Name MSiSCSI -StartupType Automatic
Start-Service -Name MSiSCSI
bcdedit /set testsigning on | Out-Null
bcdedit /set nointegritychecks on | Out-Null
New-Item -ItemType Directory -Force C:\LabQualification | Out-Null
`+windowsReplicaDataPathScript(), time.Now().UTC().Format(time.RFC3339), DataSubnet)
			r := h.execRaw(wn, 3*time.Minute, h.psArgs(prepScript)...)
			if r.GetExitCode() != 0 {
				winErrs <- fmt.Errorf("%s prep failed (%d): %s\n%s", wn, r.GetExitCode(), r.GetStdout(), r.GetStderr())
				return
			}
			if err := winprovision.ConfigureUnattendedRecovery(ctx, winNode); err != nil {
				winErrs <- fmt.Errorf("%s ConfigureUnattendedRecovery: %w", wn, err)
				return
			}
			if err := winprovision.EnsureFeatures(ctx, winNode, winprovision.FeatureOptions{Names: windowsBGPFeatures, IncludeManagementTools: true, AllowReboot: true}); err != nil {
				winErrs <- fmt.Errorf("%s EnsureFeatures(%v): %w", wn, windowsBGPFeatures, err)
				return
			}
			if r := h.execRaw(wn, 3*time.Minute, h.psArgs(windowsRRASScript)...); r.GetExitCode() != 0 || !strings.Contains(string(r.GetStdout()), "RRAS_ROUTING_READY") {
				winErrs <- fmt.Errorf("%s RRAS LAN routing (%d): %s\n%s", wn, r.GetExitCode(), r.GetStdout(), r.GetStderr())
				return
			}
			postRebootScript := windowsPostRebootScript(time.Now().UTC().Format(time.RFC3339), winIP)
			r = h.execRaw(wn, 3*time.Minute, h.psArgs(postRebootScript)...)
			if r.GetExitCode() != 0 {
				winErrs <- fmt.Errorf("%s post-reboot NIC/copy failed (%d): %s\n%s", wn, r.GetExitCode(), r.GetStdout(), r.GetStderr())
				return
			}
			if err := winNode.Put(ctx, `C:\LabQualification\runtime-transaction.ps1`, 0600, rtTx); err != nil {
				winErrs <- err
				return
			}
			if err := winNode.Put(ctx, `C:\LabQualification\runtime.toml`, 0600, rtCfg); err != nil {
				winErrs <- err
				return
			}
			stageScript := fmt.Sprintf(`
$media=(Get-Volume -FileSystemLabel LCQUAL).DriveLetter+':\'
$stage=& C:\LabQualification\runtime-transaction.ps1 -Mode Stage -Version '%s' -ArchiveSHA256 '%s' -Archive ($media+'%s') | ConvertFrom-Json
& C:\LabQualification\runtime-transaction.ps1 -Mode Apply -Version '%s' -ArchiveSHA256 '%s' -ConfigPath C:\LabQualification\runtime.toml -AllowFreshInstall | Out-Null
$stage | ConvertTo-Json -Compress
`, rtSpec.Version, rtSpec.ArchiveSHA256, rtSpec.ArchiveName, rtSpec.Version, rtSpec.ArchiveSHA256)
			sr := h.execRaw(wn, 8*time.Minute, h.psArgs(stageScript)...)
			if sr.GetExitCode() != 0 {
				winErrs <- fmt.Errorf("%s runtime-transaction failed: %s\n%s", wn, sr.GetStdout(), sr.GetStderr())
				return
			}
			var staged struct {
				Stage string `json:"stage"`
			}
			if err := json.Unmarshal(sr.GetStdout(), &staged); err != nil || staged.Stage == "" {
				winErrs <- fmt.Errorf("%s unexpected stage output: %s (%v)", wn, sr.GetStdout(), err)
				return
			}
			winImgs := runtimeimages.Images{
				Command:     []string{staged.Stage + `\bin\ctr.exe`, "--namespace", "k8s.io"},
				Snapshotter: "windows",
			}
			bootCtx, cancelBoot := context.WithTimeout(ctx, 8*time.Minute)
			err := winImgs.Import(bootCtx, winNode.Commands(), []string{
				`C:\var\lib\k0s\images\windows-cni.tar`,
				`C:\var\lib\k0s\images\windows-node.tar`,
				`C:\var\lib\k0s\images\windows-pause.tar`,
				`C:\var\lib\k0s\images\windows-proxy.tar`,
			}, true)
			cancelBoot()
			if err != nil {
				winErrs <- fmt.Errorf("%s bootstrap import: %w", wn, err)
				return
			}
			winStageMu.Lock()
			winStaged[wn] = staged.Stage
			winStageMu.Unlock()
		}()
	}

	linuxWG.Wait()
	close(linuxErrs)
	for err := range linuxErrs {
		t.Fatal(err)
	}

	var media multiNodeMediaMetadata
	rawMedia := h.run("linux-1", 15*time.Second, "cat", "/mnt/longhorn/longhorn-media.json")
	if err := json.Unmarshal(rawMedia, &media); err != nil {
		t.Fatal(err)
	}

	// 2. Start k0s controller+worker on linux-1 (with pinned air-gapped Calico + Windows images) & join linux-2, linux-3
	clusterCfg, err := multiNodeClusterConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := k0s.WriteConfig(ctx, h.lab.Node("linux-1").Commands(), "/etc/k0s/k0s.yaml", clusterCfg); err != nil {
		t.Fatal(err)
	}
	if err := k0s.Install(ctx, h.lab.Node("linux-1").Commands(), "controller", "--enable-worker", "--config=/etc/k0s/k0s.yaml", "--disable-components=metrics-server,konnectivity-server,autopilot", "--kubelet-extra-args=--node-ip="+LinuxNodeIP+" --hostname-override=linux-1"); err != nil {
		t.Fatal(err)
	}
	h.run("linux-1", time.Minute, "systemctl", "enable", "--now", "k0scontroller")
	h.waitCmd("linux-1", 5*time.Minute, "k0s", "kubectl", "get", "--raw", "/readyz")
	h.waitCmd("linux-1", 3*time.Minute, "k0s", "ctr", "--namespace=k8s.io", "version")
	h.applyCalicoBGP(ctx)

	linuxToken := bytes.TrimSpace(h.run("linux-1", time.Minute, "k0s", "token", "create", "--role=worker", "--expiry=24h"))
	var joinLinuxWG sync.WaitGroup
	joinLinuxErrs := make(chan error, len(MultiNodeLinuxNames))
	for _, ln := range MultiNodeLinuxNames {
		ln := ln
		nodeIP := MultiNodeIPs[ln]
		joinLinuxWG.Add(1)
		go func() {
			defer joinLinuxWG.Done()
			if ln != "linux-1" {
				if err := h.lab.Node(ln).Put(ctx, "/etc/k0s/worker.token", 0600, linuxToken); err != nil {
					joinLinuxErrs <- err
					return
				}
				if err := k0s.Install(ctx, h.lab.Node(ln).Commands(), "worker", "--token-file=/etc/k0s/worker.token", "--kubelet-extra-args=--node-ip="+nodeIP+" --hostname-override="+ln); err != nil {
					joinLinuxErrs <- fmt.Errorf("install worker on %s: %w", ln, err)
					return
				}
				r := h.execRaw(ln, time.Minute, "systemctl", "enable", "--now", "k0sworker")
				if r.GetExitCode() != 0 {
					joinLinuxErrs <- fmt.Errorf("start k0sworker on %s: %s\n%s", ln, r.GetStdout(), r.GetStderr())
					return
				}
				h.waitCmd(ln, 3*time.Minute, "k0s", "ctr", "--namespace=k8s.io", "version")
				r = h.execRaw(ln, 8*time.Minute, "sh", "-ec", linuxBundleImportScript+`
for f in /mnt/longhorn/linux-longhorn.tar /mnt/longhorn/linux-workloads.tar; do
  k0s ctr --namespace=k8s.io images import --platform=linux/amd64 "$f" >/dev/null
done
`)
				if r.GetExitCode() != 0 {
					joinLinuxErrs <- fmt.Errorf("import images on %s: %s\n%s", ln, r.GetStdout(), r.GetStderr())
					return
				}
			} else {
				r := h.execRaw("linux-1", 10*time.Minute, "sh", "-ec", linuxBundleImportScript+`
for f in /mnt/longhorn/linux-longhorn.tar /mnt/longhorn/linux-workloads.tar /mnt/longhorn/linux-e2e-runner.tar; do
  k0s ctr --namespace=k8s.io images import --platform=linux/amd64 "$f" >/dev/null
done
`)
				if r.GetExitCode() != 0 {
					joinLinuxErrs <- fmt.Errorf("import images on linux-1: %s\n%s", r.GetStdout(), r.GetStderr())
					return
				}
			}
		}()
	}
	joinLinuxWG.Wait()
	close(joinLinuxErrs)
	for err := range joinLinuxErrs {
		t.Fatal(err)
	}

	winWG.Wait()
	close(winErrs)
	for err := range winErrs {
		t.Fatal(err)
	}
	h.ensureSwitchBridge()

	// 3. Join both Windows workers and unpack Windows ServerCore + Longhorn WCOW layers in parallel!
	var winJoinWG sync.WaitGroup
	winJoinErrs := make(chan error, 2)
	for _, wn := range MultiNodeWindowsNames {
		wn := wn
		winIP := MultiNodeIPs[wn]
		stageDir := winStaged[wn]
		winNode := h.lab.Node(wn)
		winToken := bytes.TrimSpace(h.run("linux-1", time.Minute, "k0s", "token", "create", "--role=worker", "--expiry=24h"))
		winJoinWG.Add(1)
		go func() {
			defer winJoinWG.Done()
			if err := winNode.Put(ctx, `C:\LabQualification\token`, 0600, winToken); err != nil {
				winJoinErrs <- err
				return
			}
			h.run(wn, 30*time.Second, h.psArgs(fmt.Sprintf(`Set-Date -Date ([DateTime]::Parse('%s').ToLocalTime()) | Out-Null`, time.Now().UTC().Format(time.RFC3339)))...)
			r := h.execRaw(wn, 2*time.Minute, windowsWorkerInstallArgs(wn, winIP)...)
			if r.GetExitCode() != 0 {
				winJoinErrs <- fmt.Errorf("%s k0s install worker: %s\n%s", wn, r.GetStdout(), r.GetStderr())
				return
			}
			r = h.execRaw(wn, time.Minute, `C:\LabQualification\k0s.exe`, "start")
			if r.GetExitCode() != 0 {
				winJoinErrs <- fmt.Errorf("%s k0s start: %s\n%s", wn, r.GetStdout(), r.GetStderr())
				return
			}
			h.waitCmd("linux-1", 7*time.Minute, "k0s", "kubectl", "wait", "--for=condition=Ready", "node/"+wn, "--timeout=15s")
			h.waitCmd("linux-1", 6*time.Minute, "sh", "-ec", fmt.Sprintf(`
ready=$(k0s kubectl -n kube-system get pods -l k8s-app=calico-node-windows --field-selector spec.nodeName=%s -o jsonpath='{.items[0].status.containerStatuses[0].ready}' 2>/dev/null || true)
[ "$ready" = "true" ]
`, wn))

			qualDrive := strings.TrimSpace(string(h.run(wn, 30*time.Second, h.psArgs(`(Get-Volume -FileSystemLabel LCQUAL).DriveLetter+':\'`)...)))
			lhDrive := strings.TrimSpace(string(h.run(wn, 30*time.Second, h.psArgs(`(Get-Volume -FileSystemLabel LCLH).DriveLetter+':\'`)...)))
			winImgs := runtimeimages.Images{
				Command:     []string{stageDir + `\bin\ctr.exe`, "--namespace", "k8s.io"},
				Snapshotter: "windows",
				LocalImport: true,
			}
			t.Logf("unpacking ServerCore workload and Longhorn WCOW layers into HCSShim on %s", wn)
			unpackCtx, cancelUnpack := context.WithTimeout(ctx, 22*time.Minute)
			err := winImgs.Import(unpackCtx, winNode.Commands(), []string{
				qualDrive + `windows-workload.tar`,
				lhDrive + `windows-longhorn.tar`,
			}, false)
			cancelUnpack()
			if err != nil {
				winJoinErrs <- fmt.Errorf("%s WCOW unpack: %w", wn, err)
				return
			}
			tagScript := fmt.Sprintf(`
Set-Date -Date ([DateTime]::Parse('%s').ToLocalTime()) | Out-Null
$ctr = '%s\bin\ctr.exe'
& $ctr --namespace k8s.io images tag --force '%s' 'mcr.microsoft.com/windows/servercore:ltsc2022' 2>$null | Out-Null
& $ctr --namespace k8s.io images tag --force '%s' 'docker.io/%s' 2>$null | Out-Null
& $ctr --namespace k8s.io images tag --force 'registry.k8s.io/pause@sha256:fdc4b10480e0e8e97829b075ff7649b4ffadae1c97d35e608212dc526b82d4d0' 'registry.k8s.io/pause:3.9' 2>$null | Out-Null
`, time.Now().UTC().Format(time.RFC3339), stageDir, windowsServerCoreWorkload, media.WindowsRegistrarImage, media.WindowsRegistrarImage)
			tr := h.execRaw(wn, 2*time.Minute, h.psArgs(tagScript)...)
			if tr.GetExitCode() != 0 {
				winJoinErrs <- fmt.Errorf("%s tag images: %s\n%s", wn, tr.GetStdout(), tr.GetStderr())
				return
			}
		}()
	}
	winJoinWG.Wait()
	close(winJoinErrs)
	for err := range winJoinErrs {
		t.Fatal(err)
	}

	h.waitAllK8sNodesReady(10 * time.Minute)

	// Label all 5 nodes with topology & role labels expected by Longhorn E2E topologies.yaml + backupstores
	h.run("linux-1", time.Minute, "sh", "-ec", `
k0s kubectl label node linux-1 node-role.kubernetes.io/control-plane=true --overwrite
k0s kubectl label node linux-2 longhorn.io/test-filesystem=ext4 --overwrite
k0s kubectl label node linux-3 longhorn.io/test-filesystem=ext4 --overwrite
k0s kubectl label node linux-4 longhorn.io/test-filesystem=ext4 --overwrite
k0s kubectl label node windows-1 longhorn.io/test-filesystem=ntfs longhorn.io/test-containerd-major=2 longhorn.io/test-containerd-line=2 --overwrite
k0s kubectl label node windows-2 longhorn.io/test-filesystem=refs longhorn.io/test-containerd-major=2 longhorn.io/test-containerd-line=2 --overwrite
`)
	return media
}

func renderWindowsV1Manifest(raw []byte, media multiNodeMediaMetadata, firewallCIDRs string) []byte {
	s := string(raw)
	for repo, image := range map[string]string{
		"longhorn-manager":          media.ManagerImage,
		"longhorn-engine":           media.EngineImageA,
		"longhorn-instance-manager": media.InstanceManagerImage,
		"backing-image-manager":     media.BackingImageManagerImage,
		"csi-proxy":                 media.CSIProxyGreenImage,
	} {
		s = regexp.MustCompile(`ghcr\.io/appmana/`+regexp.QuoteMeta(repo)+`:[A-Za-z0-9_][A-Za-z0-9_.-]*(@sha256:[0-9a-f]{64})?`).ReplaceAllLiteralString(s, image)
	}
	s = strings.ReplaceAll(s, "value: LocalSubnet", fmt.Sprintf("value: %q", firewallCIDRs))
	s = strings.ReplaceAll(s, `value: "off"`, fmt.Sprintf("value: %q", firewallCIDRs))
	s = strings.ReplaceAll(s, `value: "10.244.0.0/16,10.96.0.0/12"`, fmt.Sprintf("value: %q", firewallCIDRs))
	s = strings.ReplaceAll(s, "imagePullPolicy: IfNotPresent", "imagePullPolicy: Never")
	s = strings.ReplaceAll(s, "- name: KUBELET_ROOT_DIR\n              value: C:\\var\\lib\\kubelet\n", "- name: KUBELET_ROOT_DIR\n              value: "+K0sWindowsKubeletRoot+"\n")
	return []byte(s)
}

func loadLocalOrISOWindowsV1Manifest(h *labExecHelper) []byte {
	if wd, err := os.Getwd(); err == nil {
		localPath := filepath.Clean(filepath.Join(wd, "..", "..", "forks-longhorn", "deploy", "longhorn-windows-v1.yaml"))
		if raw, readErr := os.ReadFile(localPath); readErr == nil && len(raw) > 0 {
			return raw
		}
	}
	return h.run("linux-1", 15*time.Second, "cat", "/mnt/longhorn/longhorn-windows-v1.yaml")
}

func installLonghornV1130AndTestInfra(t *testing.T, h *labExecHelper, media multiNodeMediaMetadata) {
	t.Helper()
	t.Log("installing Longhorn " + media.LonghornVersion + " + Windows V1 add-on + CSI snapshotter + S3/NFS backupstores + E2E/Pytest runner")

	// Prune any multi-arch / v1.12.2 leftovers and import the linux/amd64 + windows/amd64 Longhorn images in parallel across all nodes
	var imgWG sync.WaitGroup
	imgErrs := make(chan error, len(MultiNodeLinuxNames)+len(MultiNodeWindowsNames))
	for _, ln := range MultiNodeLinuxNames {
		ln := ln
		extra := ""
		if ln == "linux-1" || ln == PytestRunnerNode {
			extra = "/mnt/longhorn/linux-e2e-runner.tar"
		}
		imgWG.Add(1)
		go func() {
			defer imgWG.Done()
			r := h.execRaw(ln, 8*time.Minute, "sh", "-ec", fmt.Sprintf(`
rm -f /var/lib/k0s/images/*.tar
for img in $(k0s ctr --namespace=k8s.io images ls -q | grep -E ':v1\.12\.2|20261028|v1\.0\.5' || true); do
  k0s ctr --namespace=k8s.io images rm "$img" >/dev/null 2>&1 || true
done
for f in /mnt/longhorn/linux-longhorn.tar /mnt/longhorn/linux-workloads.tar %s; do
  [ -n "$f" ] || continue
  k0s ctr --namespace=k8s.io images import --platform=linux/amd64 "$f" >/dev/null
done
`+pinnedPauseContentCheck, extra))
			if r.GetExitCode() != 0 {
				imgErrs <- fmt.Errorf("prepare images on %s: %s\n%s", ln, r.GetStdout(), r.GetStderr())
			}
		}()
	}
	for _, wn := range MultiNodeWindowsNames {
		wn := wn
		imgWG.Add(1)
		go func() {
			defer imgWG.Done()
			if err := h.importWindowsLonghornMedia(wn, media.WindowsRegistrarImage); err != nil {
				imgErrs <- err
			}
		}()
	}
	imgWG.Wait()
	close(imgErrs)
	for err := range imgErrs {
		t.Fatal(err)
	}

	winAddonRendered := renderWindowsV1Manifest(loadLocalOrISOWindowsV1Manifest(h), media, DataSubnet+","+PodCIDR+","+ServiceCIDR)
	if err := h.lab.Node("linux-1").Put(h.ctx, "/opt/lh-install/longhorn-windows-v1.yaml", 0644, winAddonRendered); err != nil {
		t.Fatalf("upload rendered longhorn-windows-v1.yaml: %v", err)
	}

	h.run(PytestRunnerNode, 5*time.Minute, "sh", "-ec", `
mkdir -p /opt/longhorn-tests
rm -rf /opt/longhorn-tests/e2e /opt/longhorn-tests/manager
cp -a /mnt/longhorn/e2e /opt/longhorn-tests/e2e
cp -a /mnt/longhorn/manager /opt/longhorn-tests/manager
chmod -R u+w /opt/longhorn-tests
`)
	h.run("linux-1", 5*time.Minute, "sh", "-ec", fmt.Sprintf(`
mkdir -p /opt/lh-install /opt/longhorn-tests /var/lib/longhorn-extra/nfs-data /var/lib/longhorn-extra/rustfs-data
chmod 0777 /var/lib/longhorn-extra/rustfs-data
rm -rf /opt/longhorn-tests/e2e /opt/longhorn-tests/manager
cp -a /mnt/longhorn/e2e /opt/longhorn-tests/e2e
cp -a /mnt/longhorn/manager /opt/longhorn-tests/manager
chmod -R u+w /opt/longhorn-tests

# 1. CSI External Snapshotter CRDs + Linux-pinned controller
k0s kubectl apply -k /mnt/longhorn/csi-snapshotter/crd
python3 -c '
import yaml
with open("/mnt/longhorn/csi-snapshotter/snapshot-controller/setup-snapshot-controller.yaml") as f:
    docs = [d for d in yaml.safe_load_all(f) if d]
for d in docs:
    if d.get("kind") == "Deployment":
        d["spec"]["replicas"] = 1
        d["spec"]["minReadySeconds"] = 5
        ps = d["spec"]["template"]["spec"]
        ps["nodeSelector"] = {"kubernetes.io/os": "linux"}
        for c in ps["containers"]:
            c["image"] = "registry.k8s.io/sig-storage/snapshot-controller:v8.2.0"
            c["imagePullPolicy"] = "Never"
with open("/opt/lh-install/snapshot-controller.yaml", "w") as f:
    yaml.safe_dump_all(docs, f)
'
k0s kubectl apply -f /mnt/longhorn/csi-snapshotter/snapshot-controller/rbac-snapshot-controller.yaml
k0s kubectl apply -f /opt/lh-install/snapshot-controller.yaml

# 2. Longhorn Linux control-plane & data-plane first (wait for admission webhook before applying Windows V1 Settings!)
sed -E \
  -e 's|(docker\.io/)?longhornio/longhorn-manager:%[5]s|%[1]s|g' \
  -e 's|(docker\.io/)?longhornio/longhorn-engine:%[5]s|%[2]s|g' \
  -e 's|(docker\.io/)?longhornio/longhorn-instance-manager:%[5]s|%[3]s|g' \
  -e 's|(docker\.io/)?longhornio/backing-image-manager:%[5]s|%[6]s|g' \
  -e 's|imagePullPolicy: IfNotPresent|imagePullPolicy: Never|g' \
  /mnt/longhorn/longhorn.yaml >/opt/lh-install/longhorn.yaml
k0s kubectl apply -f /opt/lh-install/longhorn.yaml
k0s kubectl -n longhorn-system delete networkpolicy --all --ignore-not-found

# 3. RustFS S3 Backupstore + NFS Backupstore (2 GiB on /var/lib/longhorn-extra) + Air-Gapped BackingImage HTTP Server
python3 -c '
import yaml
with open("/mnt/longhorn/backupstores/nfs-backupstore.yaml") as f:
    docs = [d for d in yaml.safe_load_all(f) if d]
for d in docs:
    if d.get("kind") == "Deployment":
        ps = d["spec"]["template"]["spec"]
        ps["nodeSelector"] = {"kubernetes.io/hostname": "linux-1"}
        ps["tolerations"] = [{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"}]
        for v in ps.get("volumes", []):
            if v.get("name") == "nfs-data":
                v.pop("emptyDir", None)
                v["hostPath"] = {"path": "/var/lib/longhorn-extra/nfs-data", "type": "DirectoryOrCreate"}
        for c in ps.get("containers", []):
            c["imagePullPolicy"] = "Never"
            for e in c.get("env", []):
                if e.get("name") == "NFS_DISK_IMAGE_SIZE_MB":
                    e["value"] = "2048"
with open("/opt/lh-install/nfs-backupstore.yaml", "w") as f:
    yaml.safe_dump_all(docs, f)
'
python3 -c '
import yaml
with open("/mnt/longhorn/backupstores/rustfs-backupstore.yaml") as f:
    docs = [d for d in yaml.safe_load_all(f) if d]
for d in docs:
    if d.get("kind") == "Deployment":
        ps = d["spec"]["template"]["spec"]
        ps["nodeSelector"] = {"kubernetes.io/hostname": "linux-1"}
        ps["tolerations"] = [{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"}]
        for v in ps.get("volumes", []):
            if v.get("name") == "rustfs-volume":
                v.pop("emptyDir", None)
                v["hostPath"] = {"path": "/var/lib/longhorn-extra/rustfs-data", "type": "DirectoryOrCreate"}
        for c in ps.get("containers", []) + ps.get("initContainers", []):
            c["imagePullPolicy"] = "Never"
with open("/opt/lh-install/rustfs-backupstore.yaml", "w") as f:
    yaml.safe_dump_all(docs, f)
'
k0s kubectl apply -f /opt/lh-install/rustfs-backupstore.yaml
k0s kubectl apply -f /opt/lh-install/nfs-backupstore.yaml

cat <<EOF | k0s kubectl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: backing-image-httpd
  namespace: default
  labels:
    app: backing-image-httpd
spec:
  nodeSelector:
    kubernetes.io/hostname: linux-1
  tolerations:
  - key: node-role.kubernetes.io/control-plane
    operator: Exists
    effect: NoSchedule
  containers:
  - name: httpd
    image: %[4]s
    imagePullPolicy: Never
    command: ["python3", "-m", "http.server", "8080", "--directory", "/bi"]
    ports:
    - containerPort: 8080
    volumeMounts:
    - name: bi
      mountPath: /bi
      readOnly: true
  volumes:
  - name: bi
    hostPath:
      path: /mnt/longhorn/backing-images
---
apiVersion: v1
kind: Service
metadata:
  name: backing-image-svc
  namespace: default
spec:
  selector:
    app: backing-image-httpd
  ports:
  - port: 80
    targetPort: 8080
EOF
`, media.ManagerImage, media.EngineImageA, media.InstanceManagerImage, media.E2ERunnerImage, strings.ReplaceAll(media.LonghornVersion, ".", `\.`), media.BackingImageManagerImage))

	// Wait for Linux longhorn-manager + admission webhook before applying Windows V1 add-on (which includes Setting CRs validated by mutator/validator.longhorn.io!)
	h.waitCmd("linux-1", 6*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-manager", "--timeout=20s")
	h.waitCmd("linux-1", 4*time.Minute, "sh", "-ec", `
ep=$(k0s kubectl -n longhorn-system get endpoints longhorn-admission-webhook -o jsonpath='{.subsets[0].addresses[0].ip}' 2>/dev/null || true)
[ -n "$ep" ]
`)
	h.waitCmd("linux-1", 3*time.Minute, "k0s", "kubectl", "apply", "-f", "/opt/lh-install/longhorn-windows-v1.yaml")

	// Deploy longhorn-test-runner Pod on linux-1 with RBAC + writable /e2e & /manager mounts
	h.run("linux-1", 2*time.Minute, "sh", "-ec", fmt.Sprintf(`
cat <<'EOF' | k0s kubectl apply -f -
apiVersion: v1
kind: ServiceAccount
metadata:
  name: longhorn-test-service-account
  namespace: default
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: longhorn-test-bind
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: cluster-admin
subjects:
- kind: ServiceAccount
  name: longhorn-test-service-account
  namespace: default
%s
%s
EOF
`, testRunnerPodManifest(RobotRunnerPod, "linux-1", true, media.E2ERunnerImage, media.EngineImageB),
		testRunnerPodManifest(PytestRunnerPod, PytestRunnerNode, false, media.E2ERunnerImage, media.EngineImageB)))

	waitLonghornAllNodesAndRunnerReady(t, h)
	ensureLinuxWorkerDefaultDiskHeadroom(h)
}

func ensureLinuxWorkerDefaultDiskHeadroom(h *labExecHelper) {
	for _, vm := range LinuxWorkerNames {
		_ = h.execRaw(vm, 30*time.Second, "sh", "-ec", `
mkdir -p /etc/nvme
if [ ! -s /etc/nvme/hostid ]; then
  cat /proc/sys/kernel/random/uuid >/etc/nvme/hostid
fi
if [ ! -s /etc/nvme/hostnqn ]; then
  printf 'nqn.2014-08.org.nvmexpress:uuid:%s\n' "$(cat /etc/nvme/hostid)" >/etc/nvme/hostnqn
fi
`)
	}
	_ = h.execRaw("linux-1", 90*time.Second, "sh", "-ec", `
v2=$(k0s kubectl -n longhorn-system get settings.longhorn.io v2-data-engine -o jsonpath='{.value}' 2>/dev/null || echo "false")
if [ "$v2" != "true" ]; then
  has_block=$(k0s kubectl -n longhorn-system get nodes.longhorn.io -o json 2>/dev/null | python3 -c '
import json, sys
for item in json.load(sys.stdin).get("items", []):
    for d in ((item.get("spec") or {}).get("disks") or {}).values():
        if d.get("diskType") == "block":
            print("yes")
            sys.exit(0)
')
  if [ "$has_block" = "yes" ]; then
    k0s kubectl -n longhorn-system patch settings.longhorn.io v2-data-engine --type=merge -p '{"value":"true"}' >/dev/null 2>&1 || true
    for n in linux-2 linux-3 linux-4; do
      disable_patch=$(k0s kubectl -n longhorn-system get nodes.longhorn.io "$n" -o json 2>/dev/null | python3 -c '
import json, sys
disks = ((json.load(sys.stdin).get("spec") or {}).get("disks") or {})
upd = {k: {"allowScheduling": False} for k, d in disks.items() if d.get("diskType") == "block" and d.get("allowScheduling")}
if upd:
    print(json.dumps({"spec": {"disks": upd}}))
')
      if [ -n "$disable_patch" ]; then
        k0s kubectl -n longhorn-system patch nodes.longhorn.io "$n" --type=merge -p "$disable_patch" >/dev/null 2>&1 || true
      fi
    done
    sleep 2
    for n in linux-2 linux-3 linux-4; do
      del_patch=$(k0s kubectl -n longhorn-system get nodes.longhorn.io "$n" -o json 2>/dev/null | python3 -c '
import json, sys
disks = ((json.load(sys.stdin).get("spec") or {}).get("disks") or {})
upd = {k: None for k, d in disks.items() if d.get("diskType") == "block"}
if upd:
    print(json.dumps({"spec": {"disks": upd}}))
')
      if [ -n "$del_patch" ]; then
        k0s kubectl -n longhorn-system patch nodes.longhorn.io "$n" --type=merge -p "$del_patch" >/dev/null 2>&1 || true
      fi
    done
    k0s kubectl -n longhorn-system patch settings.longhorn.io v2-data-engine --type=merge -p '{"value":"false"}' >/dev/null 2>&1 || true
  fi
fi
k0s kubectl -n longhorn-system patch settings.longhorn.io storage-reserved-percentage-for-default-disk --type=merge -p '{"value":"15"}' >/dev/null 2>&1 || true
for n in linux-2 linux-3 linux-4; do
  patch=$(k0s kubectl -n longhorn-system get nodes.longhorn.io "$n" -o json 2>/dev/null | python3 -c '
import json, sys
doc = json.load(sys.stdin)
disks = (doc.get("spec") or {}).get("disks") or {}
cap = 10 * 1024 * 1024 * 1024
updates = {}
for name, d in disks.items():
    entry = {}
    if (d.get("path") or "").rstrip("/") == "/var/lib/longhorn" and int(d.get("storageReserved") or 0) > cap:
        entry["storageReserved"] = cap
    if d.get("tags"):
        entry["tags"] = []
    if entry:
        updates[name] = entry
if updates:
    print(json.dumps({"spec": {"disks": updates}}))
')
  if [ -n "$patch" ]; then
    k0s kubectl -n longhorn-system patch nodes.longhorn.io "$n" --type=merge -p "$patch" >/dev/null 2>&1 || true
  fi
  k0s kubectl -n longhorn-system patch nodes.longhorn.io "$n" --type=merge -p '{"spec":{"tags":[]}}' >/dev/null 2>&1 || true
done
`)
}

func waitLonghornAllNodesAndRunnerReady(t *testing.T, h *labExecHelper) {
	t.Helper()
	t.Log("waiting for Longhorn Manager, CSI, EngineImage capabilities, Backupstores, and E2E runner across all 5 nodes")
	h.waitCmd("linux-1", 6*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-manager", "--timeout=20s")
	h.waitCmd("linux-1", 6*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "deployment/longhorn-global-manager", "--timeout=20s")
	h.waitCmd("linux-1", 6*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-manager-windows", "--timeout=20s")
	h.waitCmd("linux-1", 6*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "deployment/longhorn-driver-deployer", "--timeout=20s")
	h.waitCmd("linux-1", 6*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-csi-plugin", "--timeout=20s")
	h.waitCmd("linux-1", 6*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-csi-proxy-windows", "--timeout=20s")
	h.waitCmd("linux-1", 6*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-csi-plugin-windows", "--timeout=20s")
	h.waitCmd("linux-1", 4*time.Minute, "k0s", "kubectl", "-n", "kube-system", "rollout", "status", "deployment/snapshot-controller", "--timeout=20s")
	h.waitCmd("linux-1", 4*time.Minute, "k0s", "kubectl", "-n", "default", "rollout", "status", "deployment/longhorn-test-rustfs", "--timeout=20s")
	h.waitCmd("linux-1", 4*time.Minute, "k0s", "kubectl", "-n", "default", "rollout", "status", "deployment/longhorn-test-nfs", "--timeout=20s")
	h.waitCmd("linux-1", 4*time.Minute, "k0s", "kubectl", "-n", "default", "wait", "--for=condition=Ready", "pod/backing-image-httpd", "pod/"+RobotRunnerPod, "pod/"+PytestRunnerPod, "--timeout=20s")

	// Verify all 5 Longhorn nodes + V1 InstanceManagers + EngineImage capabilities are Ready & Schedulable
	h.waitCmd("linux-1", 6*time.Minute, "sh", "-ec", `
k0s kubectl -n longhorn-system get nodes.longhorn.io -o json | python3 -c '
import json, sys
items = json.load(sys.stdin)["items"]
names = {n["metadata"]["name"]: n for n in items}
expected = {"linux-2", "linux-3", "linux-4", "windows-1", "windows-2"}
assert expected.issubset(names.keys()), f"missing nodes: {expected - set(names.keys())}"
for name in expected:
    n = names[name]
    conds = {c["type"]: c["status"] for c in (n.get("status", {}).get("conditions") or [])}
    assert conds.get("Ready") == "True", f"{name} Ready={conds}"
    assert conds.get("Schedulable") == "True", f"{name} Schedulable={conds}"
    disks = n.get("status", {}).get("diskStatus") or {}
    assert any(
        {c["type"]: c["status"] for c in (d.get("conditions") or [])}.get("Schedulable") == "True"
        for d in disks.values()
    ), f"{name} has no schedulable disk: {disks}"
'
k0s kubectl -n longhorn-system get instancemanagers.longhorn.io -o json | python3 -c '
import json, sys
items = json.load(sys.stdin)["items"]
running = {im["spec"]["nodeID"] for im in items if im.get("status", {}).get("currentState") == "running"}
expected = {"linux-2", "linux-3", "linux-4", "windows-1", "windows-2"}
assert expected.issubset(running), f"missing running IMs: {expected - running}"
'
k0s kubectl -n longhorn-system get engineimages.longhorn.io -o json | python3 -c '
import json, sys
ei = json.load(sys.stdin)["items"][0]["status"]
assert ei.get("state") == "deployed", ei
dep = ei.get("nodeDeploymentMap") or {}
caps = ei.get("nodeCapabilities") or {}
for name in ("linux-2", "linux-3", "linux-4", "windows-1", "windows-2"):
    assert dep.get(name) is True, f"{name} not deployed in {dep}"
for wn in ("windows-1", "windows-2"):
    assert "workload-fs:ntfs" in caps.get(wn, {}).get("frontend", []), f"{wn} missing capabilities: {caps}"
    assert "volume:backing-image" in caps.get(wn, {}).get("replica", []), f"{wn} missing replica backing-image capability: {caps}"
    assert "volume:backing-image" in caps.get(wn, {}).get("controller", []), f"{wn} missing controller backing-image capability: {caps}"
'
`)
}

// testRunnerPodManifest renders a privileged Longhorn test runner Pod pinned to
// node. The Robot runner lives on the tainted control plane; the pytest runner
// must sit on a Longhorn worker because the manager integration tests attach
// volumes to NODE_NAME and read their block devices locally.
func testRunnerPodManifest(name, node string, controlPlane bool, runnerImage, windowsEngineImage string) string {
	tolerations := ""
	if controlPlane {
		tolerations = `
  tolerations:
  - key: node-role.kubernetes.io/control-plane
    operator: Exists
    effect: NoSchedule`
	}
	return fmt.Sprintf(`---
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: default
spec:
  serviceAccountName: longhorn-test-service-account
  nodeSelector:
    kubernetes.io/hostname: %s%s
  containers:
  - name: runner
    image: %s
    imagePullPolicy: Never
    securityContext:
      privileged: true
    command: ["sleep", "infinity"]
    env:
    - name: NODE_NAME
      valueFrom:
        fieldRef:
          fieldPath: spec.nodeName
    - name: HOST_PROVIDER
      value: "labcontainers"
    - name: LABCONTAINERS_NODE_NAMES
      value: "linux-1,linux-2,linux-3,linux-4,windows-1,windows-2"
    - name: LABCONTAINERS_HOST_CONTROL_URL
      value: "http://%s:19555"
    - name: MANAGED_K8S_CLUSTER
      value: "false"
    - name: LONGHORN_BACKUPSTORE
      value: "s3://backupbucket@us-east-1/backupstore$rustfs-secret"
    - name: LONGHORN_BACKUPSTORE_POLL_INTERVAL
      value: "5s"
    - name: LONGHORN_WINDOWS_COMPATIBLE_ENGINE_IMAGE
      value: "%s"
    - name: WINDOWS_SANDBOX_PROBE_IMAGE
      value: "registry.k8s.io/pause:3.9"
    - name: LONGHORN_UPGRADE_TEST_ENGINE_IMAGE
      value: "%s"
    - name: LONGHORN_BACKING_IMAGE_QCOW2_URL
      value: "http://backing-image-svc.default.svc/parrot.qcow2"
    - name: LONGHORN_BACKING_IMAGE_RAW_URL
      value: "http://backing-image-svc.default.svc/parrot.raw"
    - name: ARCH
      value: "amd64"
    - name: BLOCK_DEV_PATH
      value: "/dev/disk/by-id/virtio-lc-`+LinuxBlockDiskName+`"
    volumeMounts:
    - name: e2e
      mountPath: /e2e
    - name: manager
      mountPath: /manager
    - name: dev
      mountPath: /dev
    - name: host-proc
      mountPath: /host/proc
    - name: longhorn-dir
      mountPath: /var/lib/longhorn
      mountPropagation: Bidirectional
    - name: reports
      mountPath: /tmp/test-report
  volumes:
  - name: e2e
    hostPath:
      path: /opt/longhorn-tests/e2e
  - name: manager
    hostPath:
      path: /opt/longhorn-tests/manager
  - name: dev
    hostPath:
      path: /dev
  - name: host-proc
    hostPath:
      path: /proc
  - name: longhorn-dir
    hostPath:
      path: /var/lib/longhorn
  - name: reports
    hostPath:
      path: /tmp/test-report
      type: DirectoryOrCreate
`, name, node, tolerations, runnerImage, LinuxNodeIP, windowsEngineImage, windowsEngineImage)
}

// windowsPostRebootScript configures a Windows node's data network and stages
// the k0s binaries and images after the Containers feature reboot.
func windowsPostRebootScript(now, winIP string) string {
	dns, err := (&native.Network{ServiceCIDR: ServiceCIDR}).DNSAddress(native.PrimaryFamilyIPv4)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf(`
Set-TimeZone -Id UTC
Set-Date -Date ([DateTime]::Parse('%s').ToLocalTime()) | Out-Null
$n=@(Get-NetAdapter -Physical)
if ($n.Count -ne 1) { throw "expected 1 physical NIC, got $($n.Count)" }
Set-NetIPInterface -InterfaceIndex $n[0].ifIndex -AddressFamily IPv4 -Dhcp Disabled
New-NetIPAddress -InterfaceIndex $n[0].ifIndex -IPAddress %s -PrefixLength 24 -ErrorAction SilentlyContinue | Out-Null
$media=(Get-Volume -FileSystemLabel LCQUAL).DriveLetter+':\'
Set-MpPreference -DisableRealtimeMonitoring $true -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force C:\var\lib\k0s\images | Out-Null
Copy-Item ($media+'k0s.exe') C:\LabQualification\k0s.exe -Force
foreach ($name in @('windows-cni.tar','windows-node.tar','windows-pause.tar','windows-proxy.tar')) {
  Copy-Item ($media+$name) C:\var\lib\k0s\images\ -Force
}
`, now, winIP) + windowsTimeSourceScript() + windowsClusterDNSScript(dns)
}

// windowsClusterDNSScript installs the NRPT rule that forwards .cluster.local
// to the cluster DNS service. Windows HostProcess containers use the node
// resolver and ignore the pod dnsConfig, so this is what lets them resolve
// cluster Service names.
func windowsClusterDNSScript(nameServer string) string {
	return fmt.Sprintf(`$rule = Get-DnsClientNrptRule | Where-Object { $_.Namespace -eq '.cluster.local' } | Select-Object -First 1
if ($null -eq $rule) {
  Add-DnsClientNrptRule -Namespace '.cluster.local' -NameServers '%[1]s' | Out-Null
} elseif ($rule.NameServers -notcontains '%[1]s') {
  Set-DnsClientNrptRule -Name $rule.Name -NameServers '%[1]s' | Out-Null
}
`, nameServer)
}

// windowsWorkerInstallArgs joins a Windows worker. Windows has no Longhorn V2
// data engine, so the kubelet registers the node with the upstream opt-out
// label; Longhorn then skips it when checking V2 hugepage capacity.
func windowsWorkerInstallArgs(node, nodeIP string) []string {
	return []string{`C:\LabQualification\k0s.exe`, "install", "worker", "--token-file", `C:\LabQualification\token`, "--kubelet-extra-args", "--node-ip=" + nodeIP + " --hostname-override=" + node + " --node-labels=node.longhorn.io/disable-v2-data-engine=true", "--cri-socket=remote:npipe:////./pipe/containerd-containerd"}
}

// linuxV2DataEngineHostScript provides Longhorn's V2 data engine requirements
// on a Linux worker before kubelet first starts, so the node registers with
// hugepages-2Mi capacity: 2 GiB of 2 MiB hugepages and the vfio_pci,
// uio_pci_generic and nvme_tcp modules, which the VM kernel's linux-modules
// ships.
const linuxV2DataEngineHostScript = `
test "$(uname -r)" = "` + LinuxVMKernelRelease + `"
cat >/etc/modules-load.d/longhorn-v2.conf <<'MODULES'
vfio_pci
uio_pci_generic
nvme_tcp
MODULES
modprobe vfio_pci
modprobe uio_pci_generic
modprobe nvme_tcp
cat >/etc/sysctl.d/90-longhorn-v2-hugepages.conf <<'SYSCTL'
vm.nr_hugepages = 1024
SYSCTL
sysctl -w vm.nr_hugepages=1024
grep -q '^HugePages_Total: *1024$' /proc/meminfo
mkdir -p /etc/nvme
cat /proc/sys/kernel/random/uuid >/etc/nvme/hostid
printf 'nqn.2014-08.org.nvmexpress:uuid:%s\n' "$(cat /etc/nvme/hostid)" >/etc/nvme/hostnqn
test -b /dev/disk/by-id/virtio-lc-` + LinuxBlockDiskName + `
`

// windowsReplicaDataPathScript creates C:\var\lib\longhorn, the Windows
// default data path, on the system NTFS volume. Replicas there are what the
// qualification proves; the native unit stage adds ReFS VHDX volumes.
func windowsReplicaDataPathScript() string {
	return `New-Item -ItemType Directory -Force 'C:\var\lib\longhorn' | Out-Null
$volume = Get-Volume -DriveLetter C
if ($volume.FileSystem -ne 'NTFS') { throw "C: is $($volume.FileSystem), not NTFS" }
`
}

func (h *labExecHelper) importWindowsLonghornMedia(wn, registrarImage string) error {
	probe := h.execRaw(wn, 30*time.Second, h.psArgs(`
$svc = Get-CimInstance Win32_Service -Filter "Name='containerd'"
if (-not $svc) { throw 'containerd service not found' }
$exe = ($svc.PathName -split '"')[1]
if (-not $exe) { $exe = ($svc.PathName -split ' ')[0] }
$ctr = Join-Path (Split-Path -Parent $exe) 'ctr.exe'
if (-not (Test-Path $ctr)) { throw "ctr.exe not found at $ctr" }
$lh = (Get-Volume -FileSystemLabel LCLH).DriveLetter + ':\'
Write-Output "$ctr|$lh"
`)...)
	if probe.GetExitCode() != 0 {
		return fmt.Errorf("%s discover ctr.exe: %s\n%s", wn, probe.GetStdout(), probe.GetStderr())
	}
	parts := strings.SplitN(strings.TrimSpace(string(probe.GetStdout())), "|", 2)
	if len(parts) != 2 {
		return fmt.Errorf("%s unexpected ctr probe output %q", wn, probe.GetStdout())
	}
	ctrPath, lhDrive := parts[0], parts[1]
	_ = h.execRaw(wn, 2*time.Minute, h.psArgs(fmt.Sprintf(`$ErrorActionPreference = 'Continue'
& '%[1]s' --namespace k8s.io images rm --sync 'ghcr.io/kubernetes-sigs/sig-windows/csi-proxy:v1.1.2' 'docker.io/ghcr.io/kubernetes-sigs/sig-windows/csi-proxy:v1.1.2' 2>$null | Out-Null
& '%[1]s' --namespace k8s.io snapshots --snapshotter windows rm 'sha256:9fa91c4f4be8bb5d08bcafc92d07d2a44e60ef771d6504f61521a7cd11e85453' 2>$null | Out-Null
& '%[1]s' --namespace k8s.io snapshots --snapshotter windows rm 'sha256:558722bf8366f107b8130564bd2eb988907121834437686ab5baf9d65703c706' 2>$null | Out-Null
`, ctrPath))...)
	winImgs := runtimeimages.Images{
		Command:     []string{ctrPath, "--namespace", "k8s.io"},
		Snapshotter: "windows",
		LocalImport: true,
	}
	unpackCtx, cancelUnpack := context.WithTimeout(h.ctx, 12*time.Minute)
	defer cancelUnpack()
	if err := winImgs.Import(unpackCtx, h.lab.Node(wn).Commands(), []string{lhDrive + `windows-longhorn.tar`}, false); err != nil {
		return fmt.Errorf("%s refresh windows-longhorn.tar: %w", wn, err)
	}
	tr := h.execRaw(wn, time.Minute, h.psArgs(fmt.Sprintf(`& '%s' --namespace k8s.io images tag --force '%s' 'docker.io/%s' 2>$null | Out-Null`, ctrPath, registrarImage, registrarImage))...)
	if tr.GetExitCode() != 0 {
		return fmt.Errorf("%s retag registrar: %s\n%s", wn, tr.GetStdout(), tr.GetStderr())
	}
	return nil
}
