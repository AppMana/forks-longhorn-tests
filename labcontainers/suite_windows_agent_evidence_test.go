package labcontainers

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
)

// windowsAgentGuestEvidence is run in a HostProcess pod on a Windows node
// whose guest agent stopped answering: the guest's view of its virtio-serial
// port and of qemu-ga since the boot.
const windowsAgentGuestEvidence = `
$ErrorActionPreference = 'Continue'
$boot = (Get-CimInstance Win32_OperatingSystem).LastBootUpTime
"now $((Get-Date).ToUniversalTime().ToString('o')) boot $($boot.ToUniversalTime().ToString('o'))"
Get-Service QEMU-GA | Format-List Name,Status,StartType | Out-String -Width 200
foreach ($p in @(Get-Process qemu-ga -ErrorAction SilentlyContinue)) {
  "qemu-ga pid $($p.Id) started $($p.StartTime.ToUniversalTime().ToString('o')) cpu $($p.CPU) handles $($p.HandleCount)"
  $p.Threads | Format-Table -AutoSize Id,ThreadState,WaitReason,TotalProcessorTime | Out-String -Width 200
}
foreach ($d in @(Get-PnpDevice | Where-Object { $_.FriendlyName -match 'VirtIO|Serial' })) {
  "$($d.Status) $($d.Problem) $($d.FriendlyName) $($d.InstanceId)"
  Get-PnpDeviceProperty -InstanceId $d.InstanceId -KeyName DEVPKEY_Device_DriverVersion,DEVPKEY_Device_DriverDate -ErrorAction SilentlyContinue | Format-Table -AutoSize KeyName,Data | Out-String -Width 200
}
'== System since boot: virtio, serial, PnP, qemu, and every warning or error'
Get-WinEvent -FilterHashtable @{LogName='System'; StartTime=$boot} -ErrorAction SilentlyContinue |
  Where-Object { $_.Level -le 3 -or $_.ProviderName -match 'vio|VirtIO|serial|Serial|Kernel-PnP|qemu|DeviceSetup' } |
  Sort-Object TimeCreated | Format-Table -AutoSize -Wrap TimeCreated,Id,LevelDisplayName,ProviderName,Message | Out-String -Width 300
'== qemu-ga Application events since 10 minutes before boot'
Get-WinEvent -FilterHashtable @{LogName='Application'; ProviderName='qemu-ga'; StartTime=$boot.AddMinutes(-10)} -ErrorAction SilentlyContinue |
  Sort-Object TimeCreated | Format-Table -AutoSize -Wrap TimeCreated,Id,LevelDisplayName,Message | Out-String -Width 300
`

// windowsAgentHostEvidence is run in the VM's container: the state of the
// guest agent socket QEMU serves, of the helper that is its only client, and
// of QEMU's threads.
const windowsAgentHostEvidence = `
date -u +%FT%T.%NZ
echo '== unix sockets (qga and exec)'; ss -xpn 2>&1 | grep -E 'qga|exec|Netid'
echo '== monitor tcp'; ss -tnp 2>&1 | grep -E ':4000|State'
for p in $(ps -eo pid=,comm= | awk '$2 ~ /qemu-system|labcontainers-gu/ {print $1}'); do
  echo "== pid $p $(tr '\0' ' ' < /proc/$p/cmdline | cut -c1-160)"
  echo "state $(awk '/^State/ {print $2,$3}' /proc/$p/status) wchan $(cat /proc/$p/wchan)"
  for t in /proc/$p/task/*; do echo "  task ${t##*/} $(cat $t/comm) $(awk '/^State/ {print $2}' $t/status) $(cat $t/wchan)"; done
  ls -l /proc/$p/fd 2>/dev/null | grep socket
done
`

// windowsAgentEvidence records, before a Windows VM whose guest agent stays
// silent is powered off, what its container and its guest show about the
// agent channel.
func (h *labExecHelper) windowsAgentEvidence(vm string) {
	stateDir := os.Getenv("LABCONTAINERS_STATE_DIR")
	if stateDir == "" {
		stateDir = filepath.Join(".state", "multinode")
	}
	dir := filepath.Join(stateDir, "diagnostics", "agent-silent-"+vm+"-"+time.Now().UTC().Format("20060102T150405Z"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.t.Logf("agent evidence dir %s: %v", dir, err)
		return
	}
	ctx, cancel := context.WithTimeout(h.ctx, 3*time.Minute)
	defer cancel()
	container := "clab-lc-" + h.lab.ID()[:12] + "-" + vm
	host := []string{}
	for _, args := range [][]string{
		{"docker", "exec", container, "sh", "-c", windowsAgentHostEvidence},
		{"docker", "inspect", "--format", "{{json .State}}", container},
		{"docker", "logs", "--tail", "80", container},
	} {
		out, err := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput()
		host = append(host, fmt.Sprintf("$ %s\n%s(err %v)\n", strings.Join(args[:3], " "), out, err))
	}
	writeEvidence(h, filepath.Join(dir, "host.txt"), strings.Join(host, "\n"))

	words := utf16.Encode([]rune(windowsAgentGuestEvidence))
	body := make([]byte, 2*len(words))
	for i, w := range words {
		body[2*i], body[2*i+1] = byte(w), byte(w>>8)
	}
	pod := fmt.Sprintf(`P=$(k0s kubectl get pods -A --field-selector spec.nodeName=%s -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}' | grep -E '/(longhorn-manager-windows|calico-node-windows|kube-proxy-windows)' | head -1)
[ -n "$P" ] || { echo "no HostProcess pod on %s"; exit 1; }
echo "pod $P"
k0s kubectl -n "${P%%/*}" exec "${P#*/}" -- powershell -NoProfile -NonInteractive -EncodedCommand %s`, vm, vm, base64.StdEncoding.EncodeToString(body))
	r := h.execRaw(MultiNodeLinuxNames[0], 2*time.Minute, "bash", "-c", pod)
	writeEvidence(h, filepath.Join(dir, "guest.txt"), fmt.Sprintf("exit %d\n%s\n%s", r.GetExitCode(), r.GetStdout(), r.GetStderr()))
	h.t.Logf("%s guest agent evidence in %s", vm, dir)
}

func writeEvidence(h *labExecHelper, path, content string) {
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		h.t.Logf("write %s: %v", path, err)
	}
}
