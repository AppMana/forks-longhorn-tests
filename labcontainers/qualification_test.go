package labcontainers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	labv1 "github.com/appmana/labcontainers/api/v1"
	"github.com/appmana/labcontainers/pkg/client"
	runtimeimages "github.com/appmana/labcontainers/pkg/containerd"
	clab "github.com/appmana/labcontainers/pkg/containerlab"
	k0s "github.com/appmana/labcontainers/pkg/kubernetes/k0s"
	winprovision "github.com/appmana/labcontainers/pkg/windows"
	native "github.com/k0sproject/k0s/pkg/apis/k0s/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type mediaMetadata struct {
	ManagerImage          string `json:"managerImage"`
	EngineImageA          string `json:"engineImageA"`
	EngineImageB          string `json:"engineImageB"`
	InstanceManagerImage  string `json:"instanceManagerImage"`
	CSIProxyRedImage      string `json:"csiProxyRedImage"`
	CSIProxyGreenImage    string `json:"csiProxyGreenImage"`
	WindowsRegistrarImage string `json:"windowsRegistrarImage"`
}

type runtimeInputSpec struct {
	Version         string `json:"version"`
	ArchiveName     string `json:"archiveName"`
	ArchiveSHA256   string `json:"archiveSHA256"`
	TransactionPath string `json:"transactionPath"`
	ConfigPath      string `json:"configPath"`
}

const windowsServerCoreWorkload = "mcr.microsoft.com/windows/servercore@sha256:e10503b9a4f7faafa30aa0f5d0e8e7f7ca30a4496b3b87d61178b4d7c6815fb5"

// fileSHA256 returns a file's SHA-256 digest, failing when expected is set
// and differs.
func fileSHA256(path, expected string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	got := fmt.Sprintf("%x", h.Sum(nil))
	if expected != "" && !strings.EqualFold(got, strings.TrimSpace(expected)) {
		return "", fmt.Errorf("sha256 mismatch for %s: got %s, want %s", path, got, expected)
	}
	return got, nil
}

// TestLiveLonghornWindowsV1Qualification boots an isolated Linux + Windows
// Server 2022 k0s cluster in Labcontainers and runs both live RED -> GREEN
// proofs (CSI-Proxy drop-in entrypoint & Windows Defender Firewall scoping)
// and the full Longhorn v1.13.0 + Windows V1 storage qualification matrix.
func TestLiveLonghornWindowsV1Qualification(t *testing.T) {
	qualISO := os.Getenv("LABCONTAINERS_CALICO_MEDIA")
	longhornISO := os.Getenv("LABCONTAINERS_LONGHORN_MEDIA")
	if qualISO == "" || longhornISO == "" {
		t.Skip("set LABCONTAINERS_CALICO_MEDIA and LABCONTAINERS_LONGHORN_MEDIA to run live VM qualification")
	}
	if _, err := fileSHA256(qualISO, os.Getenv("LABCONTAINERS_CALICO_MEDIA_SHA256")); err != nil {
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

	budget := 75 * time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	c, err := client.Launch(ctx, client.Options{
		LabdPath: os.Getenv("LABCONTAINERS_LABD"),
		StateDir: filepath.Clean(stateDir),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	topology := LonghornLabTopology(linuxImage, windowsImage, qualISO, longhornISO)
	source, err := clab.Source(topology)
	if err != nil {
		t.Fatal(err)
	}
	lab, err := c.Start(ctx, &labv1.LabSpec{
		Topology:            source,
		AllowExternalAccess: false,
		Nodes:               LonghornLabNodes(),
	}, budget+5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("lab session=%s artifacts=%s", lab.ID(), lab.Artifacts())
	if ttlStr := os.Getenv("LABCONTAINERS_RETAIN_TTL"); ttlStr != "" {
		ttl, err := time.ParseDuration(ttlStr)
		if err != nil {
			t.Fatal(err)
		}
		if err := lab.Keep(ctx, ttl); err != nil {
			t.Fatal(err)
		}
	}

	linux := lab.Node("linux")
	windows := lab.Node("windows")

	psArgs := func(script string) []string {
		return []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference='Stop'; " + script}
	}
	execRaw := func(node *client.Node, timeout time.Duration, args ...string) *labv1.ExecResponse {
		t.Helper()
		ectx, done := context.WithTimeout(ctx, timeout+5*time.Second)
		defer done()
		r, err := c.RPC().Exec(ectx, &labv1.ExecRequest{
			Node:          node.Ref(),
			Argv:          args,
			TimeoutMillis: timeout.Milliseconds(),
		})
		if err != nil {
			t.Fatalf("serial exec transport (%s): %v", node.Ref().GetNode(), err)
		}
		return r
	}
	run := func(node *client.Node, timeout time.Duration, args ...string) []byte {
		t.Helper()
		r := execRaw(node, timeout, args...)
		if r.ExitCode != 0 {
			t.Fatalf("exec on %s failed (exit %d) argv=%v:\nstdout=%s\nstderr=%s", node.Ref().GetNode(), r.ExitCode, args, r.Stdout, r.Stderr)
		}
		return r.Stdout
	}
	waitCmd := func(node *client.Node, duration time.Duration, args ...string) []byte {
		t.Helper()
		deadline := time.Now().Add(duration)
		var last *labv1.ExecResponse
		for time.Now().Before(deadline) {
			last = execRaw(node, 30*time.Second, args...)
			if last.ExitCode == 0 {
				return last.Stdout
			}
			time.Sleep(3 * time.Second)
		}
		t.Fatalf("timed out waiting on %s for %v:\nstdout=%s\nstderr=%s", node.Ref().GetNode(), args, last.GetStdout(), last.GetStderr())
		return nil
	}

	defer func() {
		if !t.Failed() {
			return
		}
		if ttlStr := os.Getenv("LABCONTAINERS_RETAIN_ON_FAIL"); ttlStr != "" {
			if ttl, err := time.ParseDuration(ttlStr); err == nil {
				kctx, kdone := context.WithTimeout(context.Background(), 15*time.Second)
				_ = lab.Keep(kctx, ttl)
				kdone()
				t.Logf("retained failed lab session=%s socket=%s for %s", lab.ID(), c.Socket(), ttl)
			}
		}
		r := execRaw(linux, 45*time.Second, "sh", "-c", "k0s kubectl get nodes,pods,pvc,pv -A -o wide; k0s kubectl -n longhorn-system get nodes.longhorn.io,engineimages.longhorn.io,instancemanagers.longhorn.io,volumes.longhorn.io,engines.longhorn.io,replicas.longhorn.io -o yaml | head -n 260; k0s kubectl get events -A --sort-by=.lastTimestamp | tail -n 60")
		t.Logf("Linux failure diagnostics:\n%s\n%s", r.Stdout, r.Stderr)
		wr := execRaw(windows, 45*time.Second, psArgs(`Get-NetFirewallProfile | Select-Object Name,Enabled | Format-Table -AutoSize; Get-NetFirewallRule -Name LonghornWindowsV1Inbound -ErrorAction SilentlyContinue | Format-List *; Get-IscsiSession -ErrorAction SilentlyContinue | Format-Table -AutoSize; Get-Disk | Format-Table -AutoSize; Get-Volume | Format-Table -AutoSize`)...)
		t.Logf("Windows failure diagnostics:\n%s\n%s", wr.Stdout, wr.Stderr)
	}()

	// --- Phase 1: Provision Linux & Windows VMs, Storage Disks, and k0s Cluster ---
	t.Log("Phase 1: provisioning Linux & Windows VMs, dedicated disks, and k0s v1.37.2 + Calico VXLAN")
	waitCmd(linux, 3*time.Minute, "test", "-b", "/dev/disk/by-label/LCQUAL")
	waitCmd(linux, time.Minute, "test", "-b", "/dev/disk/by-label/LCLH")
	waitCmd(linux, time.Minute, "test", "-b", "/dev/disk/by-id/virtio-lc-"+LinuxStateDiskName)
	waitCmd(linux, time.Minute, "test", "-b", "/dev/disk/by-id/virtio-lc-"+LinuxDataDiskName)

	run(linux, 3*time.Minute, "sh", "-ec", fmt.Sprintf(`
mkfs.ext4 -F /dev/disk/by-id/virtio-lc-%s
mkfs.ext4 -F /dev/disk/by-id/virtio-lc-%s
mkdir -p /var/lib/k0s /var/lib/longhorn /mnt/qualification /mnt/longhorn
mount /dev/disk/by-id/virtio-lc-%s /var/lib/k0s
mount /dev/disk/by-id/virtio-lc-%s /var/lib/longhorn
mount -o ro /dev/disk/by-label/LCQUAL /mnt/qualification
mount -o ro /dev/disk/by-label/LCLH /mnt/longhorn

iface=$(ls /sys/class/net | grep -v '^lo$')
test "$(printf '%%s\n' "$iface" | wc -l)" = 1
ip link set "$iface" up
ip addr add %s/24 dev "$iface"
ip route add %s dev "$iface"
ip route add 169.254.1.1/32 dev "$iface"
test -z "$(ip -4 route show default)"

if ! command -v iscsiadm >/dev/null 2>&1; then
  dpkg -i /mnt/longhorn/debs/*.deb || true
fi
systemctl enable --now iscsid open-iscsi 2>/dev/null || systemctl enable --now iscsid
install -m 0755 /mnt/qualification/k0s /usr/local/bin/k0s
mkdir -p /var/lib/k0s/images
cp /mnt/qualification/linux-*.tar /var/lib/k0s/images/
`, LinuxStateDiskName, LinuxDataDiskName, LinuxStateDiskName, LinuxDataDiskName, LinuxNodeIP, ServiceCIDR))

	var media mediaMetadata
	rawMedia := run(linux, 15*time.Second, "cat", "/mnt/longhorn/longhorn-media.json")
	if err := json.Unmarshal(rawMedia, &media); err != nil {
		t.Fatalf("parse longhorn-media.json: %v", err)
	}

	waitCmd(windows, 5*time.Minute, psArgs(`if (!(Get-Volume -FileSystemLabel LCQUAL -ErrorAction SilentlyContinue) -or !(Get-Volume -FileSystemLabel LCLH -ErrorAction SilentlyContinue)) { throw 'ISOs unavailable' }`)...)
	run(windows, 2*time.Minute, psArgs(fmt.Sprintf(`
Set-TimeZone -Id UTC
Set-Date -Date ([DateTime]::Parse('%s').ToLocalTime()) | Out-Null
Set-NetFirewallProfile -Profile Domain,Private,Public -Enabled True
New-NetFirewallRule -Name LabQualificationKubelet -DisplayName LabQualificationKubelet -Direction Inbound -Action Allow -Protocol TCP -LocalPort 10250 -RemoteAddress %s | Out-Null
New-NetFirewallRule -Name LabQualificationCalicoVXLAN -DisplayName LabQualificationCalicoVXLAN -Direction Inbound -Action Allow -Protocol UDP -LocalPort 4789 -RemoteAddress %s | Out-Null
Set-Service -Name MSiSCSI -StartupType Automatic
Start-Service -Name MSiSCSI
$lh=(Get-Volume -FileSystemLabel LCLH).DriveLetter+':\'
New-Item -ItemType Directory -Force C:\LabQualification,C:\var\lib\longhorn | Out-Null
Copy-Item ($lh+'app_windows.test.exe') C:\LabQualification\app_windows.test.exe
`, time.Now().UTC().Format(time.RFC3339), LinuxNodeIP, LinuxNodeIP))...)
	winUnitOut := run(windows, 30*time.Second, `C:\LabQualification\app_windows.test.exe`, "-test.v", "-test.run=TestParseWindowsFirewallRemoteAddresses")
	t.Logf("Native Windows unit test output:\n%s", winUnitOut)

	// Format dedicated 24 GiB virtio disk (serial lc-lh-refs) as ReFS mounted at R:\longhorn
	run(windows, 2*time.Minute, psArgs(`
$rawDisk = Get-Disk | Where-Object { $_.SerialNumber -ne $null -and $_.SerialNumber.Trim() -eq 'lc-lh-refs' } | Select-Object -First 1
if ($null -eq $rawDisk) {
  $rawDisk = Get-Disk | Where-Object { $_.PartitionStyle -eq 'RAW' -and $_.Size -ge 20GB } | Select-Object -First 1
}
if ($null -eq $rawDisk) { throw 'dedicated ReFS raw virtio disk not found' }
if ($rawDisk.IsOffline) { Set-Disk -Number $rawDisk.Number -IsOffline $false }
if ($rawDisk.IsReadOnly) { Set-Disk -Number $rawDisk.Number -IsReadOnly $false }
Initialize-Disk -Number $rawDisk.Number -PartitionStyle GPT
$part = New-Partition -DiskNumber $rawDisk.Number -UseMaximumSize -DriveLetter R
Format-Volume -Partition $part -FileSystem ReFS -NewFileSystemLabel 'LHREFS' -Confirm:$false | Out-Null
New-Item -ItemType Directory -Force 'R:\longhorn' | Out-Null
if ((Get-Volume -DriveLetter R).FileSystem -ne 'ReFS') { throw 'R: is not ReFS' }
`)...)

	if err := winprovision.ConfigureUnattendedRecovery(ctx, windows); err != nil {
		t.Fatalf("ConfigureUnattendedRecovery: %v", err)
	}
	if err := winprovision.EnsureFeatures(ctx, windows, winprovision.FeatureOptions{Names: []string{"Containers"}, AllowReboot: true}); err != nil {
		t.Fatalf("EnsureFeatures(Containers): %v", err)
	}

	// Re-affirm clock after any feature reboot and configure Windows NIC + service route
	run(windows, 2*time.Minute, psArgs(fmt.Sprintf(`
Set-TimeZone -Id UTC
Set-Date -Date ([DateTime]::Parse('%s').ToLocalTime()) | Out-Null
$n=@(Get-NetAdapter -Physical)
if ($n.Count -ne 1) { throw "expected 1 physical NIC, got $($n.Count)" }
Set-NetIPInterface -InterfaceIndex $n[0].ifIndex -AddressFamily IPv4 -Dhcp Disabled
New-NetIPAddress -InterfaceIndex $n[0].ifIndex -IPAddress %s -PrefixLength 24 -ErrorAction SilentlyContinue | Out-Null
if (!(Get-NetRoute -DestinationPrefix '%s' -PolicyStore ActiveStore -ErrorAction SilentlyContinue)) {
  New-NetRoute -DestinationPrefix '%s' -InterfaceIndex $n[0].ifIndex -NextHop %s | Out-Null
}
$media=(Get-Volume -FileSystemLabel LCQUAL).DriveLetter+':\'
New-Item -ItemType Directory -Force C:\var\lib\k0s\images | Out-Null
Copy-Item ($media+'k0s.exe') C:\LabQualification\k0s.exe
Copy-Item ($media+'windows-*.tar') C:\var\lib\k0s\images\
`, time.Now().UTC().Format(time.RFC3339), WindowsNodeIP, ServiceCIDR, ServiceCIDR, LinuxNodeIP))...)

	// Start Linux k0s controller+worker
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
		t.Fatal(err)
	}
	clusterCfg := &native.ClusterConfig{
		TypeMeta: metav1.TypeMeta{APIVersion: native.ClusterConfigAPIVersion, Kind: native.ClusterConfigKind},
		Spec: &native.ClusterSpec{
			API:               &native.APISpec{Address: LinuxNodeIP, SANs: []string{LinuxNodeIP}},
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
					IPAutodetectionMethod: "can-reach=" + WindowsNodeIP,
				},
				CoreDNS: &native.CoreDNS{
					Patches: native.Patches{{
						Target: native.PatchTarget{Kind: "ConfigMap", Name: "coredns", Namespace: "kube-system"},
						Patch:  native.PatchSpec{Type: native.MergePatchType, Content: string(dnsPatch)},
					}},
				},
			},
		},
	}
	if err := k0s.WriteConfig(ctx, linux.Commands(), "/etc/k0s/k0s.yaml", clusterCfg); err != nil {
		t.Fatal(err)
	}
	if err := k0s.Install(ctx, linux.Commands(), "controller", "--enable-worker", "--no-taints", "--config=/etc/k0s/k0s.yaml", "--disable-components=metrics-server,konnectivity-server,autopilot", "--kubelet-extra-args=--node-ip="+LinuxNodeIP+" --hostname-override=linux"); err != nil {
		t.Fatal(err)
	}
	run(linux, time.Minute, "k0s", "start")
	waitCmd(linux, 5*time.Minute, "k0s", "kubectl", "get", "--raw", "/readyz")

	// Import Linux Longhorn candidate images while Windows containerd installs
	t.Log("importing Linux & Windows containerd runtime and Longhorn v1.13.0 candidate images")
	waitCmd(linux, 3*time.Minute, "k0s", "ctr", "--namespace=k8s.io", "version")
	run(linux, 6*time.Minute, "k0s", "ctr", "--namespace=k8s.io", "images", "import", "/mnt/longhorn/linux-longhorn.tar")

	token := run(linux, 30*time.Second, "k0s", "token", "create", "--role=worker", "--expiry=2h")
	if err := windows.Put(ctx, `C:\LabQualification\token`, 0600, bytes.TrimSpace(token)); err != nil {
		t.Fatal(err)
	}
	if err := windows.Put(ctx, `C:\LabQualification\runtime-transaction.ps1`, 0600, rtTx); err != nil {
		t.Fatal(err)
	}
	if err := windows.Put(ctx, `C:\LabQualification\runtime.toml`, 0600, rtCfg); err != nil {
		t.Fatal(err)
	}
	stageJSON := run(windows, 8*time.Minute, psArgs(fmt.Sprintf(`
$media=(Get-Volume -FileSystemLabel LCQUAL).DriveLetter+':\'
$stage=& C:\LabQualification\runtime-transaction.ps1 -Mode Stage -Version '%s' -ArchiveSHA256 '%s' -Archive ($media+'%s') | ConvertFrom-Json
& C:\LabQualification\runtime-transaction.ps1 -Mode Apply -Version '%s' -ArchiveSHA256 '%s' -ConfigPath C:\LabQualification\runtime.toml -AllowFreshInstall | Out-Null
$stage | ConvertTo-Json -Compress
`, rtSpec.Version, rtSpec.ArchiveSHA256, rtSpec.ArchiveName, rtSpec.Version, rtSpec.ArchiveSHA256))...)
	var staged struct {
		Stage string `json:"stage"`
	}
	if err := json.Unmarshal(stageJSON, &staged); err != nil || staged.Stage == "" {
		t.Fatalf("unexpected containerd stage output: %s (%v)", stageJSON, err)
	}

	winImgs := runtimeimages.Images{
		Command:     []string{staged.Stage + `\bin\ctr.exe`, "--namespace", "k8s.io"},
		Snapshotter: "windows",
	}
	lhDrive := strings.TrimSpace(string(run(windows, 30*time.Second, psArgs(`(Get-Volume -FileSystemLabel LCLH).DriveLetter+':\'`)...)))
	bootImportCtx, cancelBootImport := context.WithTimeout(ctx, 8*time.Minute)
	err = winImgs.Import(bootImportCtx, windows.Commands(), []string{
		`C:\var\lib\k0s\images\windows-cni.tar`,
		`C:\var\lib\k0s\images\windows-node.tar`,
		`C:\var\lib\k0s\images\windows-pause.tar`,
		`C:\var\lib\k0s\images\windows-proxy.tar`,
		`C:\var\lib\k0s\images\windows-workload.tar`,
	}, true)
	cancelBootImport()
	if err != nil {
		t.Fatalf("Windows bootstrap image import: %v", err)
	}
	run(windows, 30*time.Second, psArgs(fmt.Sprintf(`Set-Date -Date ([DateTime]::Parse('%s').ToLocalTime()) | Out-Null`, time.Now().UTC().Format(time.RFC3339)))...)

	run(windows, 2*time.Minute, `C:\LabQualification\k0s.exe`, "install", "worker", "--token-file", `C:\LabQualification\token`, "--kubelet-extra-args", "--node-ip="+WindowsNodeIP+" --hostname-override=windows", "--cri-socket=remote:npipe:////./pipe/containerd-containerd")
	run(windows, time.Minute, `C:\LabQualification\k0s.exe`, "start")
	waitCmd(linux, 7*time.Minute, "k0s", "kubectl", "wait", "--for=condition=Ready", "node/linux", "node/windows", "--timeout=15s")
	waitCmd(linux, 5*time.Minute, "k0s", "kubectl", "rollout", "status", "daemonset/calico-node-windows", "-n", "kube-system", "--timeout=15s")

	t.Log("unpacking Windows ServerCore workload and Longhorn v1.13.0 candidate layers into HCSShim snapshotter")
	winImgs.LocalImport = true
	unpackCtx, cancelUnpack := context.WithTimeout(ctx, 20*time.Minute)
	err = winImgs.Import(unpackCtx, windows.Commands(), []string{
		`C:\var\lib\k0s\images\windows-workload.tar`,
		lhDrive + `windows-longhorn.tar`,
	}, false)
	cancelUnpack()
	if err != nil {
		t.Fatalf("Windows Longhorn layer unpack: %v", err)
	}
	run(windows, 30*time.Second, psArgs(fmt.Sprintf(`
Set-Date -Date ([DateTime]::Parse('%s').ToLocalTime()) | Out-Null
& '%s\bin\ctr.exe' --namespace k8s.io images tag --force '%s' 'docker.io/%s' 2>$null | Out-Null
`, time.Now().UTC().Format(time.RFC3339), staged.Stage, media.WindowsRegistrarImage, media.WindowsRegistrarImage))...)

	// Route Linux pod block from Windows host compartment (hostNetwork HostProcess pods)
	linuxPodSubnet := strings.TrimSpace(string(waitCmd(linux, time.Minute, "sh", "-ec", `
ip=$(k0s kubectl -n kube-system get pods -l k8s-app=kube-dns -o jsonpath='{.items[0].status.podIP}')
test -n "$ip"
printf '%s.0/24\n' "${ip%.*}"
`)))
	run(windows, 30*time.Second, psArgs(fmt.Sprintf(`
$idx = (Get-NetIPAddress -IPAddress '%s').InterfaceIndex
if (!(Get-NetRoute -DestinationPrefix '%s' -PolicyStore ActiveStore -ErrorAction SilentlyContinue)) {
  New-NetRoute -DestinationPrefix '%s' -InterfaceIndex $idx -NextHop '%s' -PolicyStore ActiveStore | Out-Null
}
`, WindowsNodeIP, linuxPodSubnet, linuxPodSubnet, LinuxNodeIP))...)
	t.Log("Both node/linux and node/windows are Ready with Calico VXLAN and unpacked WCOW layers!")

	kubectlApply := func(yamlDoc string) {
		t.Helper()
		actx, done := context.WithTimeout(ctx, time.Minute)
		defer done()
		if out, err := linux.Commands().Pipe(actx, strings.NewReader(yamlDoc), "k0s", "kubectl", "apply", "-f", "-"); err != nil {
			t.Fatalf("kubectl apply failed: %s: %v", out, err)
		}
	}

	// --- Phase 2: Live RED -> GREEN #1: Shared csi-proxy Drop-In Entrypoint ---
	t.Log("Phase 2 (RED -> GREEN #1): verifying csi-proxy HostProcess drop-in entrypoint without command override")
	csiProxyManifest := func(img string) string {
		return fmt.Sprintf(`apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: csi-proxy
  namespace: kube-system
spec:
  selector:
    matchLabels:
      name: csi-proxy
  updateStrategy:
    type: RollingUpdate
    rollingUpdate:
      maxUnavailable: 1
  template:
    metadata:
      labels:
        name: csi-proxy
    spec:
      hostNetwork: true
      nodeSelector:
        kubernetes.io/os: windows
      securityContext:
        windowsOptions:
          hostProcess: true
          runAsUserName: "NT AUTHORITY\\SYSTEM"
      containers:
        - name: csi-proxy
          image: %s
          imagePullPolicy: Never
          args:
            - -kubelet-path=C:\var\lib\k0s\kubelet
`, img)
	}
	kubectlApply(csiProxyManifest(media.CSIProxyRedImage))
	// Wait until kubelet attempts StartContainer and records failure (RED!)
	waitCmd(linux, 2*time.Minute, "sh", "-ec", `
status=$(k0s kubectl -n kube-system get pods -l name=csi-proxy -o jsonpath='{.items[0].status.containerStatuses[0].state.waiting.reason}:{.items[0].status.containerStatuses[0].lastState.terminated.reason}')
echo "RED csi-proxy status=$status"
case "$status" in *RunContainerError*|*CrashLoopBackOff*|*StartError*|*CreateContainerConfigError*|*Error*) exit 0;; esac
exit 1
`)
	t.Log("CONFIRMED RED #1: legacy C:\\usr\\local\\bin\\csi-proxy.exe entrypoint fails HostProcess StartContainer when command: is omitted")

	kubectlApply(csiProxyManifest(media.CSIProxyGreenImage))
	waitCmd(linux, 2*time.Minute, "k0s", "kubectl", "-n", "kube-system", "rollout", "status", "daemonset/csi-proxy", "--timeout=15s")
	waitCmd(windows, time.Minute, psArgs(`
foreach ($pipe in 'csi-proxy-iscsi-v1alpha2','csi-proxy-volume-v2alpha1','csi-proxy-disk-v1','csi-proxy-filesystem-v1') {
  if (-not (Test-Path "\\.\pipe\$pipe")) { throw "missing pipe $pipe" }
}
`)...)
	t.Log("CONFIRMED GREEN #1: drop-in csi-proxy DaemonSet is Running and serving all CSI-Proxy named pipes!")

	// --- Phase 3: Install Longhorn v1.13.0 Control Plane (Untainted Mixed-OS Cluster!) ---
	t.Log("Phase 3: installing Longhorn v1.13.0 control plane on untainted mixed-OS cluster")
	run(linux, 2*time.Minute, "sh", "-ec", fmt.Sprintf(`
sed -E \
  -e 's|(docker\.io/)?longhornio/longhorn-manager:v1\.13\.0|%s|g' \
  -e 's|(docker\.io/)?longhornio/longhorn-engine:v1\.13\.0|%s|g' \
  -e 's|(docker\.io/)?longhornio/longhorn-instance-manager:v1\.13\.0|%s|g' \
  -e 's|/var/lib/kubelet|/var/lib/k0s/kubelet|g' \
  /mnt/longhorn/longhorn.yaml > /tmp/longhorn-lab.yaml
k0s kubectl apply -f /tmp/longhorn-lab.yaml
`, media.ManagerImage, media.EngineImageA, media.InstanceManagerImage))

	waitCmd(linux, 5*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-manager", "--timeout=20s")
	waitCmd(linux, 5*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "deployment/longhorn-global-manager", "--timeout=20s")
	waitCmd(linux, 5*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "deployment/longhorn-driver-deployer", "--timeout=20s")
	waitCmd(linux, 5*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "deployment/longhorn-ui", "--timeout=20s")
	waitCmd(linux, 5*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-csi-plugin", "--timeout=20s")
	for _, sidecar := range []string{"csi-attacher", "csi-provisioner", "csi-resizer", "csi-snapshotter"} {
		waitCmd(linux, 3*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "deployment/"+sidecar, "--timeout=20s")
	}

	// Verify ZERO Linux control-plane pods landed on untainted node/windows!
	nonLinuxPlacement := strings.TrimSpace(string(run(linux, 30*time.Second, "sh", "-ec", `
k0s kubectl -n longhorn-system get pods -o json | python3 -c '
import json, sys
for p in json.load(sys.stdin).get("items", []):
    node = p.get("spec", {}).get("nodeName") or ""
    pod_os = (p.get("spec", {}).get("nodeSelector") or {}).get("kubernetes.io/os", "")
    if node and node != "linux" and pod_os != "windows":
        print(p["metadata"]["name"] + "=" + node)
'
`)))
	if nonLinuxPlacement != "" {
		t.Fatalf("Linux control-plane pods scheduled onto non-Linux node: %s", nonLinuxPlacement)
	}
	t.Log("CONFIRMED GREEN #2: all Longhorn v1.13.0 Linux control-plane workloads (including longhorn-global-manager, driver-deployer, ui, csi-plugin) scheduled strictly on node/linux!")

	// --- Phase 4: Live RED -> GREEN #2: Windows Defender Firewall Scoping ---
	t.Log("Phase 4 (RED -> GREEN #3): verifying Windows Defender Firewall blocks cross-node Longhorn traffic until LONGHORN_WINDOWS_FIREWALL_REMOTE_ADDRESSES reconciles inbound rules")
	applyWindowsAddon := func(firewallRemotes string) {
		run(linux, time.Minute, "sh", "-ec", fmt.Sprintf(`
sed \
  -e '/kind: DaemonSet/{N;N;/name: longhorn-csi-proxy-windows/,/^---$/d}' \
  -e 's|ghcr.io/appmana/longhorn-manager:[^[:space:]]*|%s|g' \
  -e 's|ghcr.io/appmana/longhorn-engine:[^[:space:]]*|%s|g' \
  -e 's|ghcr.io/appmana/longhorn-instance-manager:[^[:space:]]*|%s|g' \
  -e 's|C:\\var\\lib\\kubelet|C:\\var\\lib\\k0s\\kubelet|g' \
  -e 's|value: LocalSubnet|value: "%s"|g' \
  /mnt/longhorn/longhorn-windows-v1.yaml > /tmp/longhorn-windows-addon.yaml
k0s kubectl apply -f /tmp/longhorn-windows-addon.yaml
`, media.ManagerImage, media.EngineImageA, media.InstanceManagerImage, firewallRemotes))
	}
	// Strip longhorn-csi-proxy-windows cleanly using python/jq/awk so single shared kube-system/csi-proxy is used
	renderWindowsAddon := func(firewallRemotes string, onlyManagerRBAC bool) string {
		raw := string(run(linux, 15*time.Second, "cat", "/mnt/longhorn/longhorn-windows-v1.yaml"))
		var docs []string
		for _, doc := range strings.Split(raw, "\n---") {
			if strings.Contains(doc, "name: longhorn-csi-proxy-windows") {
				continue
			}
			if onlyManagerRBAC && (strings.Contains(doc, "kind: Setting") || strings.Contains(doc, "kind: StorageClass") || strings.Contains(doc, "name: longhorn-csi-plugin-windows")) {
				continue
			}
			docs = append(docs, doc)
		}
		joined := strings.Join(docs, "\n---")
		joined = strings.ReplaceAll(joined, "C:\\var\\lib\\kubelet", "C:\\var\\lib\\k0s\\kubelet")
		joined = strings.ReplaceAll(joined, "value: LocalSubnet", fmt.Sprintf("value: %q", firewallRemotes))
		for _, oldPrefix := range []string{
			"ghcr.io/appmana/longhorn-manager:windows-v1-20260717.13",
			"ghcr.io/appmana/longhorn-manager:windows-v1-1.13.0.1",
			"ghcr.io/appmana/longhorn-engine:windows-v1-20260717.5",
			"ghcr.io/appmana/longhorn-engine:windows-v1-1.13.0.1",
			"ghcr.io/appmana/longhorn-instance-manager:windows-v1-20260717.6",
			"ghcr.io/appmana/longhorn-instance-manager:windows-v1-1.13.0.1",
		} {
			switch {
			case strings.Contains(oldPrefix, "longhorn-manager"):
				joined = strings.ReplaceAll(joined, oldPrefix, media.ManagerImage)
			case strings.Contains(oldPrefix, "longhorn-engine"):
				joined = strings.ReplaceAll(joined, oldPrefix, media.EngineImageA)
			case strings.Contains(oldPrefix, "longhorn-instance-manager"):
				joined = strings.ReplaceAll(joined, oldPrefix, media.InstanceManagerImage)
			}
		}
		return joined
	}
	_ = applyWindowsAddon

	// First deploy RBAC + longhorn-manager-windows with firewall reconciliation disabled ("disabled") -> RED!
	kubectlApply(renderWindowsAddon("disabled", true))
	waitCmd(linux, 3*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-manager-windows", "--timeout=20s")
	// Verify local Windows listener is up on 192.0.2.20:9500, while cross-node 192.0.2.20:9500 from Linux is BLOCKED by Windows Firewall!
	waitCmd(windows, time.Minute, psArgs(fmt.Sprintf(`Invoke-WebRequest -UseBasicParsing -Uri 'http://%s:9500/v1' -TimeoutSec 5 | Out-Null`, WindowsNodeIP))...)
	redProbe := execRaw(linux, 15*time.Second, "sh", "-ec", fmt.Sprintf("curl --fail --silent --show-error --connect-timeout 3 --max-time 5 http://%s:9500/v1", WindowsNodeIP))
	if redProbe.ExitCode == 0 {
		t.Fatalf("expected Windows Defender Firewall to block cross-node TCP 9500 when firewall rule is disabled, but curl succeeded")
	}
	t.Logf("CONFIRMED RED #2: with Windows Firewall enabled and rule disabled, Linux -> Windows :9500 failed as expected (exit=%d)", redProbe.ExitCode)

	// Now enable scoped firewall reconciliation ("192.0.2.0/24,10.244.0.0/16") on manager first so :9500-:9503 open before applying Longhorn Settings -> GREEN!
	// Disable podSelector-only internal NetworkPolicies per deploy/longhorn-windows-v1-values.yaml
	// so Windows hostNetwork HostProcess managers and instance managers reach Linux pods.
	run(linux, 30*time.Second, "k0s", "kubectl", "-n", "longhorn-system", "delete", "networkpolicy", "--all", "--ignore-not-found")
	kubectlApply(renderWindowsAddon(DataSubnet+","+PodCIDR, true))
	waitCmd(linux, 3*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-manager-windows", "--timeout=20s")
	waitCmd(linux, time.Minute, "sh", "-ec", fmt.Sprintf("curl --fail --silent --show-error --connect-timeout 3 --max-time 5 http://%s:9500/v1 >/dev/null", WindowsNodeIP))
	kubectlApply(renderWindowsAddon(DataSubnet+","+PodCIDR, false))
	waitCmd(linux, 3*time.Minute, "k0s", "kubectl", "-n", "longhorn-system", "rollout", "status", "daemonset/longhorn-csi-plugin-windows", "--timeout=20s")
	t.Log("CONFIRMED GREEN #3: LonghornWindowsV1Inbound rule reconciled and Linux -> Windows :9500 succeeded with Windows Firewall enabled!")

	// Wait for both Longhorn nodes, InstanceManagers, and EngineImage (including Windows capabilities!) to be Ready/Deployed
	waitCmd(linux, 4*time.Minute, "sh", "-ec", `
k0s kubectl -n longhorn-system get nodes.longhorn.io -o json | python3 -c '
import json, sys
items = {n["metadata"]["name"]: n for n in json.load(sys.stdin)["items"]}
for req in ("linux", "windows"):
    conds = items[req].get("status", {}).get("conditions") or []
    assert any(c.get("type") == "Ready" and c.get("status") == "True" for c in conds), req
'
k0s kubectl -n longhorn-system get engineimages.longhorn.io -o json | python3 -c '
import json, sys
items = json.load(sys.stdin)["items"]
assert items, "no engineimages"
st = items[0].get("status", {})
ndm = st.get("nodeDeploymentMap") or {}
caps = (st.get("nodeCapabilities") or {}).get("windows", {}).get("frontend") or []
assert st.get("state") == "deployed" and ndm.get("linux") is True and ndm.get("windows") is True and "workload-fs:refs" in caps, st
'
`)
	t.Log("Both Longhorn nodes (linux & windows) Ready and EngineImage deployed with verified Windows capabilities!")

	// Verify Windows V1 InstanceManager is created and Running even when system-managed-components-node-selector sets kubernetes.io/os:linux!
	waitCmd(linux, 2*time.Minute, "sh", "-ec", `
k0s kubectl -n longhorn-system get instancemanagers.longhorn.io -o json | python3 -c '
import json, sys
ims = json.load(sys.stdin)["items"]
assert any(im.get("spec", {}).get("nodeID") == "windows" and im.get("status", {}).get("currentState") == "running" for im in ims), ims
'
`)
	t.Log("CONFIRMED GREEN #4: Windows V1 InstanceManager is Running while system-managed-components-node-selector=kubernetes.io/os:linux!")

	// Also verify v1.13.0 syncEngineImageDaemonSetNodeSelector preserves kubernetes.io/os=linux when setting is cleared while detached!
	run(linux, time.Minute, "sh", "-ec", `
k0s kubectl -n longhorn-system patch settings.longhorn.io system-managed-components-node-selector --type=merge -p '{"value":""}'
sleep 5
ei_ds=$(k0s kubectl -n longhorn-system get daemonset -o name | grep '^daemonset.apps/engine-image-ei-' | grep -v -- '-windows$' | head -n 1)
os_sel=$(k0s kubectl -n longhorn-system get "$ei_ds" -o jsonpath='{.spec.template.spec.nodeSelector.kubernetes\.io/os}')
test "$os_sel" = "linux"
k0s kubectl -n longhorn-system patch settings.longhorn.io system-managed-components-node-selector --type=merge -p '{"value":"kubernetes.io/os:linux"}'
`)
	t.Log("CONFIRMED GREEN #5: syncEngineImageDaemonSetNodeSelector preserved kubernetes.io/os=linux when system-managed-components-node-selector was empty!")

	// Register dedicated ReFS disk R:\longhorn on node/windows with tag "refs", preserving the auto-discovered default-disk-<hash> entry
	run(linux, 2*time.Minute, "sh", "-ec", `
def_disk=$(k0s kubectl -n longhorn-system get nodes.longhorn.io windows -o json | python3 -c 'import json,sys; print(next(k for k in json.load(sys.stdin)["spec"]["disks"] if k.startswith("default-disk")))')
test -n "$def_disk"
k0s kubectl -n longhorn-system patch nodes.longhorn.io windows --type=merge -p "{
  \"spec\": {
    \"disks\": {
      \"$def_disk\": {
        \"allowScheduling\": true,
        \"diskType\": \"filesystem\",
        \"path\": \"C:\\\\var\\\\lib\\\\longhorn\",
        \"storageReserved\": 2147483648
      },
      \"refs-disk\": {
        \"allowScheduling\": true,
        \"diskType\": \"filesystem\",
        \"path\": \"R:\\\\longhorn\",
        \"storageReserved\": 1073741824,
        \"tags\": [\"refs\"]
      }
    }
  }
}"
`)
	waitCmd(linux, 2*time.Minute, "sh", "-ec", `
k0s kubectl -n longhorn-system get nodes.longhorn.io windows -o json | python3 -c '
import json, sys
conds = ((json.load(sys.stdin).get("status", {}).get("diskStatus") or {}).get("refs-disk") or {}).get("conditions") or []
assert any(c.get("type") == "Schedulable" and c.get("status") == "True" for c in conds), conds
'
`)
	t.Log("Windows dedicated ReFS disk (R:\\longhorn) is Ready and Schedulable!")

	// Define StorageClasses for our qualification matrix
	kubectlApply(`apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: lh-linux-rwo
provisioner: driver.longhorn.io
allowVolumeExpansion: true
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
parameters:
  numberOfReplicas: "1"
  dataEngine: "v1"
  fsType: "ext4"
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: lh-win-ntfs-1r
provisioner: driver.longhorn.io
allowVolumeExpansion: true
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
parameters:
  numberOfReplicas: "1"
  dataEngine: "v1"
  fsType: "ntfs"
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: lh-win-refs-1r
provisioner: driver.longhorn.io
allowVolumeExpansion: true
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
parameters:
  numberOfReplicas: "1"
  dataEngine: "v1"
  fsType: "refs"
  diskSelector: "refs"
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: lh-win-strict-local
provisioner: driver.longhorn.io
allowVolumeExpansion: true
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
parameters:
  numberOfReplicas: "1"
  dataLocality: "strict-local"
  dataEngine: "v1"
  fsType: "ntfs"
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: lh-mixed-win-2r
provisioner: driver.longhorn.io
allowVolumeExpansion: true
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
parameters:
  numberOfReplicas: "2"
  dataEngine: "v1"
  fsType: "ntfs"
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: lh-mixed-linux-2r
provisioner: driver.longhorn.io
allowVolumeExpansion: true
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
parameters:
  numberOfReplicas: "2"
  dataEngine: "v1"
  fsType: "ext4"
`)

	// --- Phase 5: Linux V1 RWO Baseline (Write + SHA-256 + Restart Persistence) ---
	t.Log("Phase 5: testing Linux V1 RWO volume write + SHA-256 readback + restart persistence")
	kubectlApply(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-linux-rwo
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: lh-linux-rwo
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: writer-linux-1
spec:
  nodeSelector:
    kubernetes.io/os: linux
  containers:
    - name: app
      image: docker.io/library/alpine:3.20
      imagePullPolicy: Never
      command: ["sh", "-c", "sleep 3600"]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: pvc-linux-rwo
`)
	waitCmd(linux, 3*time.Minute, "k0s", "kubectl", "wait", "--for=condition=Ready", "pod/writer-linux-1", "--timeout=15s")
	linuxHash := strings.TrimSpace(string(run(linux, time.Minute, "k0s", "kubectl", "exec", "writer-linux-1", "--", "sh", "-ec", `
dd if=/dev/urandom of=/data/payload.bin bs=1M count=4 status=none
sync
sha256sum /data/payload.bin | awk '{print $1}'
`)))
	run(linux, 2*time.Minute, "k0s", "kubectl", "delete", "pod/writer-linux-1", "--wait=true")
	kubectlApply(`apiVersion: v1
kind: Pod
metadata:
  name: writer-linux-2
spec:
  nodeSelector:
    kubernetes.io/os: linux
  containers:
    - name: app
      image: docker.io/library/alpine:3.20
      imagePullPolicy: Never
      command: ["sh", "-c", "sleep 3600"]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: pvc-linux-rwo
`)
	waitCmd(linux, 3*time.Minute, "k0s", "kubectl", "wait", "--for=condition=Ready", "pod/writer-linux-2", "--timeout=15s")
	linuxHash2 := strings.TrimSpace(string(run(linux, 30*time.Second, "k0s", "kubectl", "exec", "writer-linux-2", "--", "sh", "-ec", "sha256sum /data/payload.bin | awk '{print $1}'")))
	if linuxHash == "" || linuxHash != linuxHash2 {
		t.Fatalf("Linux RWO persistence hash mismatch: %q != %q", linuxHash, linuxHash2)
	}
	run(linux, 2*time.Minute, "k0s", "kubectl", "delete", "pod/writer-linux-2", "pvc/pvc-linux-rwo", "--wait=true")
	t.Logf("Linux RWO volume PASSED (SHA-256=%s)", linuxHash)

	winPodYAML := func(podName, pvcName string) string {
		return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
spec:
  nodeSelector:
    kubernetes.io/os: windows
  containers:
    - name: app
      image: %s
      imagePullPolicy: Never
      command: ["powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "Start-Sleep -Seconds 3600"]
      volumeMounts:
        - name: data
          mountPath: C:\data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: %s
`, podName, windowsServerCoreWorkload, pvcName)
	}

	// --- Phase 6: Windows V1 NTFS RWO Volume (Write + SHA-256 + Restart Persistence) ---
	t.Log("Phase 6: testing Windows V1 NTFS RWO volume write + SHA-256 readback + restart persistence")
	kubectlApply(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-win-ntfs
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: lh-win-ntfs-1r
  resources:
    requests:
      storage: 1Gi
---
` + winPodYAML("pod-win-ntfs-1", "pvc-win-ntfs"))
	waitCmd(linux, 5*time.Minute, "k0s", "kubectl", "wait", "--for=condition=Ready", "pod/pod-win-ntfs-1", "--timeout=15s")
	winNTFSHash := strings.TrimSpace(string(run(linux, time.Minute, "k0s", "kubectl", "exec", "pod-win-ntfs-1", "--", "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", `
$bytes = New-Object byte[] (4 * 1024 * 1024)
[System.Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
[System.IO.File]::WriteAllBytes('C:\data\payload.bin', $bytes)
Write-VolumeCache -FileSystemPath 'C:\data' -ErrorAction SilentlyContinue
(Get-FileHash -Algorithm SHA256 -LiteralPath 'C:\data\payload.bin').Hash
`)))
	run(linux, 2*time.Minute, "k0s", "kubectl", "delete", "pod/pod-win-ntfs-1", "--wait=true")
	kubectlApply(winPodYAML("pod-win-ntfs-2", "pvc-win-ntfs"))
	waitCmd(linux, 5*time.Minute, "k0s", "kubectl", "wait", "--for=condition=Ready", "pod/pod-win-ntfs-2", "--timeout=15s")
	winNTFSHash2 := strings.TrimSpace(string(run(linux, time.Minute, "k0s", "kubectl", "exec", "pod-win-ntfs-2", "--", "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", `(Get-FileHash -Algorithm SHA256 -LiteralPath 'C:\data\payload.bin').Hash`)))
	if winNTFSHash == "" || !strings.EqualFold(winNTFSHash, winNTFSHash2) {
		t.Fatalf("Windows NTFS RWO persistence hash mismatch: %q != %q", winNTFSHash, winNTFSHash2)
	}
	t.Logf("Windows NTFS RWO volume PASSED (SHA-256=%s)", winNTFSHash)

	// --- Phase 7: Live Windows V1 Engine Image Upgrade on Attached Volume (pod-win-ntfs-2) ---
	t.Log("Phase 7: testing live Windows V1 engine image upgrade on attached NTFS volume")
	run(linux, time.Minute, "sh", "-ec", fmt.Sprintf(`
curl --fail --silent --show-error -X POST -H 'Content-Type: application/json' \
  -d '{"image":"%s"}' \
  http://%s:9500/v1/engineimages >/dev/null
`, media.EngineImageB, WindowsNodeIP))
	waitCmd(linux, 4*time.Minute, "sh", "-ec", fmt.Sprintf(`
k0s kubectl -n longhorn-system get engineimages.longhorn.io -o json | python3 -c '
import json, sys
want = %q
assert any(
    i.get("spec", {}).get("image") == want
    and i.get("status", {}).get("state") == "deployed"
    and (i.get("status", {}).get("nodeDeploymentMap") or {}).get("linux") is True
    and (i.get("status", {}).get("nodeDeploymentMap") or {}).get("windows") is True
    for i in json.load(sys.stdin)["items"]
)
'
`, media.EngineImageB))

	pvName := strings.TrimSpace(string(run(linux, 30*time.Second, "k0s", "kubectl", "get", "pvc", "pvc-win-ntfs", "-o", "jsonpath={.spec.volumeName}")))
	iscsiBefore := strings.TrimSpace(string(run(windows, 30*time.Second, psArgs(fmt.Sprintf(`@(Get-IscsiSession | Where-Object { $_.TargetNodeAddress -like '*%s*' }).SessionIdentifier -join ','`, pvName))...)))
	if iscsiBefore == "" {
		t.Fatalf("expected active MSiSCSI session for %s before live upgrade", pvName)
	}
	run(linux, time.Minute, "sh", "-ec", fmt.Sprintf(`
curl --fail --silent --show-error -X POST -H 'Content-Type: application/json' \
  -d '{"image":"%s"}' \
  http://%s:9500/v1/volumes/%s?action=engineUpgrade >/dev/null
`, media.EngineImageB, WindowsNodeIP, pvName))
	waitCmd(linux, 3*time.Minute, "sh", "-ec", fmt.Sprintf(`
cur=$(k0s kubectl -n longhorn-system get volumes.longhorn.io %s -o jsonpath='{.status.currentImage}')
state=$(k0s kubectl -n longhorn-system get volumes.longhorn.io %s -o jsonpath='{.status.state}')
test "$cur" = "%s" && test "$state" = "attached"
`, pvName, pvName, media.EngineImageB))
	iscsiAfter := strings.TrimSpace(string(run(windows, 30*time.Second, psArgs(fmt.Sprintf(`@(Get-IscsiSession | Where-Object { $_.TargetNodeAddress -like '*%s*' }).SessionIdentifier -join ','`, pvName))...)))
	if iscsiAfter != iscsiBefore {
		t.Fatalf("MSiSCSI session changed during live engine upgrade: before=%q after=%q", iscsiBefore, iscsiAfter)
	}
	postUpgradeCheck := strings.TrimSpace(string(run(linux, time.Minute, "k0s", "kubectl", "exec", "pod-win-ntfs-2", "--", "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", `
$h1 = (Get-FileHash -Algorithm SHA256 -LiteralPath 'C:\data\payload.bin').Hash
[System.IO.File]::WriteAllText('C:\data\post-upgrade.txt', 'upgraded-ok')
$txt = [System.IO.File]::ReadAllText('C:\data\post-upgrade.txt')
"$h1|$txt"
`)))
	if !strings.EqualFold(postUpgradeCheck, winNTFSHash+"|upgraded-ok") {
		t.Fatalf("unexpected post-live-upgrade data check: %s", postUpgradeCheck)
	}
	run(linux, 2*time.Minute, "k0s", "kubectl", "delete", "pod/pod-win-ntfs-2", "pvc/pvc-win-ntfs", "--wait=true")
	t.Logf("Live Windows V1 engine image upgrade PASSED (session=%s unbroken, data intact)!", iscsiAfter)

	// --- Phase 8: Windows V1 ReFS RWO Volume on Dedicated ReFS Disk ---
	t.Log("Phase 8: testing Windows V1 ReFS RWO volume on dedicated ReFS disk")
	kubectlApply(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-win-refs
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: lh-win-refs-1r
  resources:
    requests:
      storage: 2Gi
---
` + winPodYAML("pod-win-refs", "pvc-win-refs"))
	waitCmd(linux, 5*time.Minute, "k0s", "kubectl", "wait", "--for=condition=Ready", "pod/pod-win-refs", "--timeout=15s")
	refsPV := strings.TrimSpace(string(run(linux, 30*time.Second, "k0s", "kubectl", "get", "pvc", "pvc-win-refs", "-o", "jsonpath={.spec.volumeName}")))
	refsFS := strings.TrimSpace(string(run(windows, 30*time.Second, psArgs(fmt.Sprintf(`
$sess = Get-IscsiSession | Where-Object { $_.TargetNodeAddress -like '*%s*' } | Select-Object -First 1
$disk = Get-IscsiSession -SessionIdentifier $sess.SessionIdentifier | Get-Disk | Select-Object -First 1
$vol = $disk | Get-Partition | Get-Volume | Where-Object { $_.FileSystem -ne $null } | Select-Object -First 1
$vol.FileSystem
`, refsPV))...)))
	if !strings.EqualFold(refsFS, "ReFS") {
		t.Fatalf("expected published Windows volume filesystem ReFS, got %q", refsFS)
	}
	refsHash := strings.TrimSpace(string(run(linux, time.Minute, "k0s", "kubectl", "exec", "pod-win-refs", "--", "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", `
$b = New-Object byte[] (2 * 1024 * 1024)
[System.Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($b)
[System.IO.File]::WriteAllBytes('C:\data\refs.bin', $b)
(Get-FileHash -Algorithm SHA256 -LiteralPath 'C:\data\refs.bin').Hash
`)))
	if len(refsHash) != 64 {
		t.Fatalf("unexpected ReFS SHA-256 output: %q", refsHash)
	}
	run(linux, 2*time.Minute, "k0s", "kubectl", "delete", "pod/pod-win-refs", "pvc/pvc-win-refs", "--wait=true")
	t.Logf("Windows ReFS RWO volume PASSED (FileSystem=%s, SHA-256=%s)!", refsFS, refsHash)

	// --- Phase 9: Windows Strict-Local NTFS Volume (Named Pipe Data Server Protocol) ---
	t.Log("Phase 9: testing Windows V1 strict-local NTFS volume (named-pipe data server)")
	kubectlApply(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-win-strict
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: lh-win-strict-local
  resources:
    requests:
      storage: 1Gi
---
` + winPodYAML("pod-win-strict", "pvc-win-strict"))
	waitCmd(linux, 5*time.Minute, "k0s", "kubectl", "wait", "--for=condition=Ready", "pod/pod-win-strict", "--timeout=15s")
	strictCheck := strings.TrimSpace(string(run(linux, time.Minute, "k0s", "kubectl", "exec", "pod-win-strict", "--", "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", `
[System.IO.File]::WriteAllText('C:\data\strict.txt', 'strict-local-npipe-ok')
[System.IO.File]::ReadAllText('C:\data\strict.txt')
`)))
	if strictCheck != "strict-local-npipe-ok" {
		t.Fatalf("unexpected strict-local readback: %q", strictCheck)
	}
	run(linux, 2*time.Minute, "k0s", "kubectl", "delete", "pod/pod-win-strict", "pvc/pvc-win-strict", "--wait=true")
	t.Log("Windows strict-local NTFS volume PASSED!")

	// --- Phase 10: Mixed-OS Replicas (Both Directions!) + Link-Cut Isolation Proof ---
	t.Log("Phase 10: testing heterogeneous mixed-OS 2-replica volumes (Windows engine + Linux/Windows replicas AND Linux engine + Linux/Windows replicas)")
	kubectlApply(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-mixed-win
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: lh-mixed-win-2r
  resources:
    requests:
      storage: 1Gi
---
` + winPodYAML("pod-mixed-win", "pvc-mixed-win") + `---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-mixed-linux
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: lh-mixed-linux-2r
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: pod-mixed-linux
spec:
  nodeSelector:
    kubernetes.io/os: linux
  containers:
    - name: app
      image: docker.io/library/alpine:3.20
      imagePullPolicy: Never
      command: ["sh", "-c", "sleep 3600"]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: pvc-mixed-linux
`)
	waitCmd(linux, 5*time.Minute, "k0s", "kubectl", "wait", "--for=condition=Ready", "pod/pod-mixed-win", "pod/pod-mixed-linux", "--timeout=15s")
	for _, pvc := range []string{"pvc-mixed-win", "pvc-mixed-linux"} {
		vol := strings.TrimSpace(string(run(linux, 30*time.Second, "k0s", "kubectl", "get", "pvc", pvc, "-o", "jsonpath={.spec.volumeName}")))
		waitCmd(linux, 3*time.Minute, "sh", "-ec", fmt.Sprintf(`
nodes=$(k0s kubectl -n longhorn-system get replicas.longhorn.io -l longhornvolume=%s -o json | python3 -c 'import json,sys; print(",".join(sorted(r["spec"]["nodeID"] for r in json.load(sys.stdin)["items"])))')
modes=$(k0s kubectl -n longhorn-system get engines.longhorn.io -l longhornvolume=%s -o json | python3 -c 'import json,sys; items=json.load(sys.stdin)["items"]; print(",".join(sorted((items[0].get("status",{}).get("replicaModeMap") or {}).values())) if items else "")')
test "$nodes" = "linux,windows" && test "$modes" = "RW,RW"
`, vol, vol))
	}
	mixedWinOut := strings.TrimSpace(string(run(linux, time.Minute, "k0s", "kubectl", "exec", "pod-mixed-win", "--", "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", `
[System.IO.File]::WriteAllText('C:\data\mixed.txt', 'mixed-win-2r-ok')
[System.IO.File]::ReadAllText('C:\data\mixed.txt')
`)))
	mixedLinOut := strings.TrimSpace(string(run(linux, time.Minute, "k0s", "kubectl", "exec", "pod-mixed-linux", "--", "sh", "-ec", `
printf 'mixed-linux-2r-ok' > /data/mixed.txt && sync && cat /data/mixed.txt
`)))
	if mixedWinOut != "mixed-win-2r-ok" || mixedLinOut != "mixed-linux-2r-ok" {
		t.Fatalf("unexpected mixed-OS replica I/O: win=%q linux=%q", mixedWinOut, mixedLinOut)
	}
	t.Log("Both mixed-OS 2-replica directions (Windows engine + Linux/Windows replicas AND Linux engine + Linux/Windows replicas) PASSED!")

	// --- Phase 11: Labcontainers Link-Cut Isolation Proof ---
	t.Log("Phase 11: cutting declared L2 link windows:eth1 via Labcontainers RPC to prove zero host-network bypass")
	fault, err := lab.SetLink(ctx, "windows", "eth1", false)
	if err != nil {
		t.Fatal(err)
	}
	linkRestored := false
	defer func() {
		if !linkRestored {
			rctx, done := context.WithTimeout(context.Background(), 15*time.Second)
			defer done()
			_ = fault.Revert(rctx)
		}
	}()
	cutProbe := execRaw(linux, 15*time.Second, "sh", "-ec", fmt.Sprintf("curl --fail --silent --connect-timeout 3 --max-time 4 http://%s:9500/v1", WindowsNodeIP))
	if cutProbe.ExitCode == 0 {
		t.Fatal("cross-node Longhorn traffic succeeded while declared link was down (unexpected bypass)")
	}
	if err := fault.Revert(ctx); err != nil {
		t.Fatal(err)
	}
	linkRestored = true
	waitCmd(linux, 2*time.Minute, "sh", "-ec", fmt.Sprintf("curl --fail --silent --connect-timeout 3 --max-time 5 http://%s:9500/v1 >/dev/null", WindowsNodeIP))
	run(linux, 2*time.Minute, "k0s", "kubectl", "delete", "pod/pod-mixed-win", "pod/pod-mixed-linux", "pvc/pvc-mixed-win", "pvc/pvc-mixed-linux", "--wait=true")

	t.Log("LONGHORN_WINDOWS_V1_13_0_QUALIFICATION_COMPLETE")
}
