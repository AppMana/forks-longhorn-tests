package labcontainers

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	native "github.com/k0sproject/k0s/pkg/apis/k0s/v1beta1"
	"github.com/srl-labs/containerlab/links"
	"gopkg.in/yaml.v3"
)

func siblingRepo(t *testing.T, envKey, dirName string) string {
	t.Helper()
	if v := os.Getenv(envKey); v != "" {
		return v
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Clean(filepath.Join(wd, "..", "..", dirName))
	if _, err := os.Stat(candidate); err != nil {
		t.Skipf("sibling repository %s not present (%s unset)", candidate, envKey)
	}
	return candidate
}

func TestLabcontainersTopologyIsolation(t *testing.T) {
	cfg := LonghornLabTopology("linux-vm:test", "windows-vm:test", "/tmp/qual.iso", "/tmp/lh.iso")
	if cfg.Mgmt != nil {
		t.Fatal("Longhorn lab topology must not declare an implicit management or WAN network")
	}
	for _, node := range []string{"linux", "windows"} {
		def := cfg.Topology.Nodes[node]
		if def == nil {
			t.Fatalf("missing node %s", node)
		}
		if def.NetworkMode != "none" {
			t.Fatalf("node %s has NetworkMode=%q; want \"none\"", node, def.NetworkMode)
		}
		if def.ImagePullPolicy != "Never" {
			t.Fatalf("node %s has ImagePullPolicy=%q; want \"Never\"", node, def.ImagePullPolicy)
		}
	}
	if len(cfg.Topology.Links) != 1 {
		t.Fatalf("expected exactly 1 dataplane link, got %d", len(cfg.Topology.Links))
	}
	endpoints := cfg.Topology.Links[0].Link.(*links.LinkBriefRaw).Endpoints
	if len(endpoints) != 2 || endpoints[0] != "linux:eth1" || endpoints[1] != "windows:eth1" {
		t.Fatalf("unexpected dataplane endpoints: %v", endpoints)
	}
	res := LonghornLabNodes()
	if res["linux"].Control != "qga" || res["windows"].Control != "qga" {
		t.Fatalf("expected serial QGA control on both nodes, got %+v", res)
	}
	if len(res["linux"].Disks) != 2 || len(res["windows"].Disks) != 1 {
		t.Fatalf("expected dedicated Linux and Windows ReFS disks, got %+v", res)
	}

	multi := LonghornMultiNodeTopology("linux-vm:test", "windows-vm:test", "alpine:3.20", "/tmp/qual.iso", "/tmp/lh.iso")
	if multi.Mgmt != nil {
		t.Fatal("Multi-node Longhorn lab topology must not declare an implicit management or WAN network")
	}
	for _, node := range []string{"switch", "linux-1", "linux-2", "linux-3", "linux-4", "windows-1", "windows-2"} {
		def := multi.Topology.Nodes[node]
		if def == nil {
			t.Fatalf("missing multi-node topology node %s", node)
		}
		if def.NetworkMode != "none" {
			t.Fatalf("node %s has NetworkMode=%q; want \"none\"", node, def.NetworkMode)
		}
		if def.ImagePullPolicy != "Never" {
			t.Fatalf("node %s has ImagePullPolicy=%q; want \"Never\"", node, def.ImagePullPolicy)
		}
	}
	if len(multi.Topology.Links) != 6 {
		t.Fatalf("expected 6 switch star links in multi-node topology, got %d", len(multi.Topology.Links))
	}
	multiSpecs := LonghornMultiNodeSpecs()
	for _, vm := range []string{"linux-1", "linux-2", "linux-3", "linux-4", "windows-1", "windows-2"} {
		if multiSpecs[vm] == nil || multiSpecs[vm].Control != "qga" {
			t.Fatalf("expected QGA serial control on %s, got %+v", vm, multiSpecs[vm])
		}
	}
}

// TestManifestLinuxControlPlanePinning verifies that every workload in the
// stock Longhorn manifest pins kubernetes.io/os=linux so untainted Windows
// nodes never schedule Linux control-plane pods.
func TestManifestLinuxControlPlanePinning(t *testing.T) {
	longhornRepo := siblingRepo(t, "LONGHORN_REPO", "forks-longhorn")
	manifestPath := filepath.Join(longhornRepo, "deploy", "longhorn.yaml")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	checked := 0
	for {
		var doc map[string]any
		err := dec.Decode(&doc)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("decode %s: %v", manifestPath, err)
		}
		if len(doc) == 0 {
			continue
		}
		kind, _ := doc["kind"].(string)
		switch kind {
		case "Deployment", "DaemonSet", "StatefulSet", "Job":
		default:
			continue
		}
		meta, _ := doc["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		spec, _ := doc["spec"].(map[string]any)
		tmpl, _ := spec["template"].(map[string]any)
		podSpec, _ := tmpl["spec"].(map[string]any)
		nodeSelector, _ := podSpec["nodeSelector"].(map[string]any)
		osVal, _ := nodeSelector["kubernetes.io/os"].(string)
		checked++
		if osVal != "linux" {
			t.Errorf("%s/%s in deploy/longhorn.yaml has nodeSelector.kubernetes.io/os=%q; want \"linux\" for untainted mixed-OS safety", kind, name, osVal)
		}
	}
	if checked < 4 {
		t.Fatalf("expected at least 4 control-plane workloads in deploy/longhorn.yaml, found %d", checked)
	}
}

// TestCSIProxyHostProcessDropInEntrypoint verifies that forks-csi-proxy stages
// csi-proxy.exe at the image root with a relative entrypoint so standard
// Kubernetes HostProcess csi-proxy DaemonSets (which omit command:) work as a
// drop-in upgrade on containerd 2.x while preserving /usr/local/bin/csi-proxy.exe.
func TestCSIProxyHostProcessDropInEntrypoint(t *testing.T) {
	csiProxyRepo := siblingRepo(t, "CSI_PROXY_REPO", "forks-csi-proxy")
	dockerfilePath := filepath.Join(csiProxyRepo, "Dockerfile.windows")
	contentBytes, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(contentBytes)
	if !strings.Contains(content, "COPY bin/csi-proxy.exe C:/csi-proxy.exe") {
		t.Errorf("Dockerfile.windows must stage C:/csi-proxy.exe for containerd 2.x HostProcess relative entrypoint resolution; got:\n%s", content)
	}
	if !strings.Contains(content, "COPY bin/csi-proxy.exe C:/usr/local/bin/csi-proxy.exe") {
		t.Errorf("Dockerfile.windows must keep C:/usr/local/bin/csi-proxy.exe for explicit sandbox-path callers; got:\n%s", content)
	}
	if !strings.Contains(content, `ENTRYPOINT ["csi-proxy.exe"`) {
		t.Errorf("Dockerfile.windows ENTRYPOINT must use relative \"csi-proxy.exe\" (not host-absolute C:\\usr\\local\\bin\\csi-proxy.exe); got:\n%s", content)
	}
}

// TestWindowsManagerFirewallReconciliation verifies that longhorn-manager on
// Windows reconciles scoped inbound Windows Defender Firewall rules when
// Windows Firewall is enabled, and that longhorn-windows-v1.yaml configures it.
func TestWindowsManagerFirewallReconciliation(t *testing.T) {
	managerRepo := siblingRepo(t, "LONGHORN_MANAGER_REPO", "forks-longhorn-manager")
	envCheckPath := filepath.Join(managerRepo, "app", "environment_check_windows.go")
	envCheckBytes, err := os.ReadFile(envCheckPath)
	if err != nil {
		t.Fatal(err)
	}
	envCheck := string(envCheckBytes)
	for _, needle := range []string{
		"LONGHORN_WINDOWS_FIREWALL_REMOTE_ADDRESSES",
		"LonghornWindowsV1Inbound",
		"3260",
		"8000-8099",
		"8500-8501",
		"9500-9503",
		"10000-20000",
		"30000-31000",
	} {
		if !strings.Contains(envCheck, needle) {
			t.Errorf("app/environment_check_windows.go missing %q for scoped Windows Firewall reconciliation", needle)
		}
	}

	longhornRepo := siblingRepo(t, "LONGHORN_REPO", "forks-longhorn")
	addonPath := filepath.Join(longhornRepo, "deploy", "longhorn-windows-v1.yaml")
	addonBytes, err := os.ReadFile(addonPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(addonBytes), "LONGHORN_WINDOWS_FIREWALL_REMOTE_ADDRESSES") {
		t.Errorf("deploy/longhorn-windows-v1.yaml must configure LONGHORN_WINDOWS_FIREWALL_REMOTE_ADDRESSES on longhorn-manager-windows")
	}

	valuesPath := filepath.Join(longhornRepo, "deploy", "longhorn-windows-v1-values.yaml")
	valuesBytes, err := os.ReadFile(valuesPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(valuesBytes), "restrictInternalTraffic: false") {
		t.Errorf("deploy/longhorn-windows-v1-values.yaml must set networkPolicies.restrictInternalTraffic=false so podSelector-only NetworkPolicies do not block Windows hostNetwork HostProcess components")
	}
}

// TestDynamicDriverAndNodeControllerMixedOSSafety verifies that dynamic CSI
// driver detection/sidecar pods pin kubernetes.io/os=linux and that Windows
// V1 InstanceManagers are preserved when system-managed-components-node-selector
// carries kubernetes.io/os:linux.
func TestDynamicDriverAndNodeControllerMixedOSSafety(t *testing.T) {
	managerRepo := siblingRepo(t, "LONGHORN_MANAGER_REPO", "forks-longhorn-manager")

	procArgBytes, err := os.ReadFile(filepath.Join(managerRepo, "app", "get_proc_arg.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(procArgBytes), `linuxNodeSelector[corev1.LabelOSStable] = "linux"`) {
		t.Error("app/get_proc_arg.go must pin detection pods to kubernetes.io/os=linux")
	}

	csiDeployBytes, err := os.ReadFile(filepath.Join(managerRepo, "csi", "deployment_util.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(csiDeployBytes), `linuxNodeSelector[corev1.LabelOSStable] = "linux"`) {
		t.Error("csi/deployment_util.go must pin CSI sidecar deployments to kubernetes.io/os=linux")
	}

	nodeCtrlBytes, err := os.ReadFile(filepath.Join(managerRepo, "controller", "node_controller.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(nodeCtrlBytes), `isWindowsKubernetesNode(kubeNode) && nodeSelector[corev1.LabelOSStable] == "linux"`) {
		t.Error("controller/node_controller.go must not exclude Windows V1 InstanceManagers when system-managed-components-node-selector sets kubernetes.io/os:linux")
	}

	for _, relPath := range []string{
		filepath.Join("controller", "share_manager_controller.go"),
		filepath.Join("controller", "recurring_job_controller.go"),
		filepath.Join("controller", "support_bundle_controller.go"),
	} {
		raw, err := os.ReadFile(filepath.Join(managerRepo, relPath))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `linuxNodeSelector[corev1.LabelOSStable] = "linux"`) {
			t.Errorf("%s must pin Linux-only system-managed pods to kubernetes.io/os=linux", relPath)
		}
	}

	for _, relPath := range []string{
		filepath.Join("controller", "backing_image_manager_controller.go"),
		filepath.Join("controller", "backing_image_data_source_controller.go"),
	} {
		raw, err := os.ReadFile(filepath.Join(managerRepo, relPath))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "platformNodeSelector(nodeSelector, kubeNode)") {
			t.Errorf("%s must select target node OS via platformNodeSelector(nodeSelector, kubeNode)", relPath)
		}
		if !strings.Contains(string(raw), "WithWindowsHostProcessLabels") {
			t.Errorf("%s must attach Windows HostProcess Calico labels via WithWindowsHostProcessLabels", relPath)
		}
	}
}

type windowsCSIContainer struct {
	daemonSet string
	name      string
	command   []string
	args      []string
	env       map[string]string
}

func windowsCSIContainers(t *testing.T, raw []byte) []windowsCSIContainer {
	t.Helper()
	var out []windowsCSIContainer
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var doc struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name    string   `yaml:"name"`
							Command []string `yaml:"command"`
							Args    []string `yaml:"args"`
							Env     []struct {
								Name  string `yaml:"name"`
								Value string `yaml:"value"`
							} `yaml:"env"`
						} `yaml:"containers"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		err := dec.Decode(&doc)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if doc.Kind != "DaemonSet" || (doc.Metadata.Name != "longhorn-csi-proxy-windows" && doc.Metadata.Name != "longhorn-csi-plugin-windows") {
			continue
		}
		for _, c := range doc.Spec.Template.Spec.Containers {
			env := map[string]string{}
			for _, e := range c.Env {
				env[e.Name] = e.Value
			}
			out = append(out, windowsCSIContainer{doc.Metadata.Name, c.Name, c.Command, c.Args, env})
		}
	}
	if len(out) != 3 {
		t.Fatalf("expected 3 Windows CSI containers (csi-proxy, node-driver-registrar, longhorn-csi-plugin), found %d", len(out))
	}
	return out
}

// TestWindowsCSIKubeletRootFromEnv guards the Windows CSI entrypoints. An
// inline multi-line PowerShell -Command script that probed for the k0s
// kubelet root exited 0 with no output under containerd HostProcess on a live
// mixed cluster, so all three containers crash-looped. Each container now runs
// its binary directly through cmd.exe and takes every kubelet path from
// KUBELET_ROOT_DIR, which defaults to the stock kubelet root.
// TestWindowsNodeClusterDNSRule pins the Windows node DNS setup. Windows
// HostProcess containers use the node resolver and ignore the pod dnsConfig,
// so Windows nodes need an NRPT rule sending .cluster.local to the cluster DNS
// service, as production Windows node provisioning installs it.
func TestWindowsNodeClusterDNSRule(t *testing.T) {
	dns, err := (&native.Network{ServiceCIDR: ServiceCIDR}).DNSAddress(native.PrimaryFamilyIPv4)
	if err != nil {
		t.Fatal(err)
	}
	script := windowsClusterDNSScript(dns)
	for _, want := range []string{
		`$rule = Get-DnsClientNrptRule | Where-Object { $_.Namespace -eq '.cluster.local' } | Select-Object -First 1`,
		`Add-DnsClientNrptRule -Namespace '.cluster.local' -NameServers '` + dns + `' | Out-Null`,
		`} elseif ($rule.NameServers -notcontains '` + dns + `') {`,
		`Set-DnsClientNrptRule -Name $rule.Name -NameServers '` + dns + `' | Out-Null`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("Windows cluster DNS script missing %q:\n%s", want, script)
		}
	}
	if post := windowsPostRebootScript("2026-01-01T00:00:00Z", WindowsNodeIP); !strings.Contains(post, script) {
		t.Errorf("Windows node post-reboot script does not install the cluster DNS rule:\n%s", post)
	}
}

func TestWindowsCSIKubeletRootFromEnv(t *testing.T) {
	longhornRepo := siblingRepo(t, "LONGHORN_REPO", "forks-longhorn")
	raw, err := os.ReadFile(filepath.Join(longhornRepo, "deploy", "longhorn-windows-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range windowsCSIContainers(t, raw) {
		id := c.daemonSet + "/" + c.name
		if strings.Join(c.command, " ") != `C:\Windows\System32\cmd.exe /S /C` {
			t.Errorf("%s command = %q; want cmd.exe /S /C running the binary directly", id, c.command)
		}
		for _, a := range c.args {
			if strings.Contains(a, "\n") || strings.Contains(strings.ToLower(a), "powershell") {
				t.Errorf("%s has an inline script argument %q", id, a)
			}
		}
		if got := c.env["KUBELET_ROOT_DIR"]; got != `C:\var\lib\kubelet` {
			t.Errorf("%s KUBELET_ROOT_DIR = %q; want default C:\\var\\lib\\kubelet", id, got)
		}
		all := append(append([]string{}, c.args...), func() []string {
			var v []string
			for k, val := range c.env {
				if k != "KUBELET_ROOT_DIR" {
					v = append(v, val)
				}
			}
			return v
		}()...)
		for _, v := range all {
			if strings.Contains(strings.ToLower(v), `c:\var\lib\kubelet`) {
				t.Errorf("%s hard-codes the kubelet root in %q; derive it from $(KUBELET_ROOT_DIR)", id, v)
			}
		}
	}
}

// TestRenderWindowsV1ManifestUsesK0sKubeletRoot checks the lab renders the
// k0s Windows kubelet root into every Windows CSI container.
func TestRenderWindowsV1ManifestUsesK0sKubeletRoot(t *testing.T) {
	longhornRepo := siblingRepo(t, "LONGHORN_REPO", "forks-longhorn")
	raw, err := os.ReadFile(filepath.Join(longhornRepo, "deploy", "longhorn-windows-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	rendered := renderWindowsV1Manifest(raw, multiNodeMediaMetadata{}, DataSubnet)
	for _, c := range windowsCSIContainers(t, rendered) {
		if got := c.env["KUBELET_ROOT_DIR"]; got != K0sWindowsKubeletRoot {
			t.Errorf("%s/%s KUBELET_ROOT_DIR = %q after render; want %q", c.daemonSet, c.name, got, K0sWindowsKubeletRoot)
		}
	}
}

// TestControlPlaneIsolatedFromLonghornWorkers keeps the harness off the nodes
// Longhorn tests drain, taint and crash: linux-1 is a tainted control plane
// running the Robot runner and backup stores, and three Linux workers remain
// for Longhorn replicas, with the pytest runner on one of them.
func TestControlPlaneIsolatedFromLonghornWorkers(t *testing.T) {
	if len(LinuxWorkerNames) != 3 {
		t.Fatalf("want 3 Linux Longhorn workers, got %v", LinuxWorkerNames)
	}
	for _, n := range LinuxWorkerNames {
		if n == "linux-1" {
			t.Fatal("linux-1 is the control plane and must not be a Longhorn worker")
		}
	}
	if !slices.Contains(LinuxWorkerNames, PytestRunnerNode) {
		t.Fatalf("pytest runner node %s must be a Longhorn worker", PytestRunnerNode)
	}

	src, err := os.ReadFile("suite_qualification_test.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), `"--no-taints"`) {
		t.Fatal("k0s controller must keep its control-plane taint")
	}

	robot := testRunnerPodManifest(RobotRunnerPod, "linux-1", true, "runner:test", "engine:test")
	if !strings.Contains(robot, "key: node-role.kubernetes.io/control-plane") {
		t.Fatalf("Robot runner must tolerate the control-plane taint:\n%s", robot)
	}
	pytest := testRunnerPodManifest(PytestRunnerPod, PytestRunnerNode, false, "runner:test", "engine:test")
	if strings.Contains(pytest, "tolerations:") {
		t.Fatalf("pytest runner must not tolerate the control-plane taint:\n%s", pytest)
	}
	for _, m := range []string{robot, pytest} {
		for _, want := range []string{
			"fieldPath: spec.nodeName",
			"name: LONGHORN_UPGRADE_TEST_ENGINE_IMAGE\n      value: \"engine:test\"",
			"value: \"http://backing-image-svc.default.svc/parrot.qcow2\"",
			"value: \"http://backing-image-svc.default.svc/parrot.raw\"",
		} {
			if !strings.Contains(m, want) {
				t.Fatalf("runner manifest missing %q:\n%s", want, m)
			}
		}
	}
}

// TestRobotRunsGracefullyInOwnReportDir keeps each Robot suite's report apart
// and stops Robot with SIGINT before the exec deadline so output.xml survives.
func TestRobotRunsGracefullyInOwnReportDir(t *testing.T) {
	cmd := robotCommand("Mixed", "linux-mixed-replicas", 30*time.Minute, "-s", "test_windows_v1", "-t", "Test Linux Engine With Linux And Windows Replicas")
	for _, want := range []string{
		"exec -n default " + RobotRunnerPod + " --",
		"timeout --preserve-status --signal=INT --kill-after=240 1800 ./run.sh -d /tmp/test-report/Mixed ",
		"sleep 1920 & s=$!; wait $s; kill -s INT -- -$t;",
		" -v KUBELET_ROOT_DIR:" + K0sLinuxKubeletRoot + " ",
		`"Test Linux Engine With Linux And Windows Replicas"`,
		">/tmp/test-report/Mixed/console.log",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("robot command missing %q:\n%s", want, cmd)
		}
	}
	if !slices.Contains(robotDestructiveTags, "uninstall") || !slices.Contains(robotDestructiveTags, "node-delete") {
		t.Fatalf("Robot suites must exclude destructive tags, got %v", robotDestructiveTags)
	}
	// k0s Linux workers run kubelet under K0sLinuxKubeletRoot, so host-side
	// keywords must take the kubelet root from the KUBELET_ROOT_DIR variable.
	for _, f := range []string{"../e2e/keywords/host.resource", "../e2e/keywords/variables.resource"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if f == "../e2e/keywords/host.resource" && strings.Contains(string(b), "/var/lib/kubelet/") {
			t.Errorf("%s hard-codes /var/lib/kubelet; use ${KUBELET_ROOT_DIR}", f)
		}
		if f == "../e2e/keywords/variables.resource" && !strings.Contains(string(b), "${KUBELET_ROOT_DIR}    /var/lib/kubelet\n") {
			t.Errorf("%s must default ${KUBELET_ROOT_DIR} to /var/lib/kubelet", f)
		}
	}
}

// TestHelmExtractionUsesContainerdImageName runs the runner image under the
// name containerd stores it by; ctr does not normalize short Docker names.
func TestHelmExtractionUsesContainerdImageName(t *testing.T) {
	script := helmExtractScript("longhornio/longhorn-e2e-test:lab")
	if !strings.Contains(script, " run --rm docker.io/longhornio/longhorn-e2e-test:lab extract-helm ") {
		t.Fatalf("helm extraction must use the fully qualified image name:\n%s", script)
	}
}

// TestStrictLocalDrainScript pins the strict-local drain case to the
// production drain policy, a Longhorn worker, and the post-uncordon checks.
func TestStrictLocalDrainScript(t *testing.T) {
	if slices.Contains([]string{"linux-1"}, strictLocalDrainNode) || !slices.Contains(LinuxWorkerNames, strictLocalDrainNode) {
		t.Fatalf("strict-local drain must target a Linux Longhorn worker, got %s", strictLocalDrainNode)
	}
	plain := strictLocalDrainScript("s", strictLocalDrainNode, "")
	skip := strictLocalDrainScript("s", strictLocalDrainNode, "true")
	for _, want := range []string{
		`"value":"block-for-eviction-if-contains-last-replica"`,
		"dataLocality: strict-local",
		"k0s kubectl drain \"$node\" --ignore-daemonsets --delete-emptydir-data --force",
		"k0s kubectl cordon \"$node\"",
		"k0s kubectl uncordon \"$node\"",
		"3 minutes after uncordon",
		"was not reclaimed after the drain",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("strict-local drain script missing %q", want)
		}
	}
	if strings.Index(plain, "k0s kubectl cordon") > strings.Index(plain, "k0s kubectl drain") {
		t.Fatal("the node must stay cordoned with the pod attached before the drain evicts it")
	}
	if strings.Contains(plain, "skip-strict-local-volume-eviction-on-node-drain") {
		t.Fatal("default-settings case must not set the skip setting")
	}
	if !strings.Contains(skip, `skip-strict-local-volume-eviction-on-node-drain --type merge -p '{"value":"true"}'`) ||
		!strings.Contains(skip, `if [ -n "true" ]`) {
		t.Fatal("skip case must set the setting and check the replica count while cordoned")
	}
}

// TestRenderWindowsV1ManifestUsesMediaImages keeps the air-gapped lab off
// GHCR whatever release-set tag the add-on manifest carries: every AppMana
// image in it is swapped for the image the media ships.
func TestRenderWindowsV1ManifestUsesMediaImages(t *testing.T) {
	longhornRepo := siblingRepo(t, "LONGHORN_REPO", "forks-longhorn")
	raw, err := os.ReadFile(filepath.Join(longhornRepo, "deploy", "longhorn-windows-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	media := multiNodeMediaMetadata{
		ManagerImage:             "media/manager:lab",
		EngineImageA:             "media/engine:lab",
		InstanceManagerImage:     "media/im:lab",
		BackingImageManagerImage: "media/bim:lab",
		CSIProxyGreenImage:       "media/csi-proxy:lab",
	}
	rendered := string(renderWindowsV1Manifest(raw, media, DataSubnet))
	if i := strings.Index(rendered, "ghcr.io/appmana/"); i >= 0 {
		t.Fatalf("rendered add-on still pulls from GHCR: %q", rendered[i:min(len(rendered), i+80)])
	}
	for _, img := range []string{media.ManagerImage, media.EngineImageA, media.InstanceManagerImage, media.BackingImageManagerImage, media.CSIProxyGreenImage} {
		if !strings.Contains(rendered, img) {
			t.Errorf("rendered add-on does not use %s", img)
		}
	}
	if !strings.Contains(rendered, fmt.Sprintf("value: %q", DataSubnet)) {
		t.Errorf("rendered add-on did not substitute LONGHORN_WINDOWS_FIREWALL_REMOTE_ADDRESSES=%q", DataSubnet)
	}
}

// TestRustFSBackupstoreEndpointResolvesOnWindowsNodes keeps the S3 backup
// target reachable from Windows replicas. Their instance managers run as
// HostProcess containers on the node resolver, which only forwards
// .cluster.local names to the cluster DNS, so the endpoint must be a fully
// qualified Service name that the backupstore certificate covers.
func TestRustFSBackupstoreEndpointResolvesOnWindowsNodes(t *testing.T) {
	raw, err := os.ReadFile("../manager/integration/deploy/backupstores/rustfs-backupstore.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	secrets := 0
	for {
		var doc struct {
			Kind       string            `yaml:"kind"`
			Data       map[string]string `yaml:"data"`
			StringData map[string]string `yaml:"stringData"`
		}
		if err := dec.Decode(&doc); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if doc.Kind != "Secret" {
			continue
		}
		secrets++
		endpoint, err := base64.StdEncoding.DecodeString(doc.Data["AWS_ENDPOINTS"])
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(string(endpoint))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(u.Hostname(), ".svc.cluster.local") {
			t.Errorf("AWS_ENDPOINTS host %q is not a fully qualified .svc.cluster.local Service name", u.Hostname())
		}
		block, _ := pem.Decode([]byte(doc.StringData["AWS_CERT"]))
		if block == nil {
			t.Fatal("AWS_CERT is not PEM")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		if err := cert.VerifyHostname(u.Hostname()); err != nil {
			t.Errorf("AWS_CERT does not cover %q: %v", u.Hostname(), err)
		}
	}
	if secrets != 2 {
		t.Fatalf("expected the default and longhorn-system rustfs secrets, got %d", secrets)
	}
}

// TestWindowsNativeUnitTestsRunOnEachFilesystem keeps the native Windows unit
// stage in qualify-all, running every binary in full on NTFS and on ReFS with
// 4 KiB and 64 KiB clusters.
func TestWindowsNativeUnitTestsRunOnEachFilesystem(t *testing.T) {
	mk, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mk), "qualify-all: test-contracts provision test-windows-unit ") {
		t.Errorf("qualify-all must run test-windows-unit right after provision")
	}
	media, err := os.ReadFile("package_media.py")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range windowsNativeUnitTests {
		if !strings.Contains(string(media), `stage / "`+u.Binary+`"`) {
			t.Errorf("package_media.py does not build %s", u.Binary)
		}
		if strings.Contains(strings.Join(u.Args, " "), "-test.run") {
			t.Errorf("%s must run its whole package on every volume, got %q", u.Name, u.Args)
		}
		for _, v := range windowsNativeUnitVolumes {
			checkWindowsNativeUnitScript(t, u.Binary, u.Binary, u.Args, v.Dir)
		}
	}
	for _, r := range windowsNativeUnitRedBaselines {
		if len(r.MustFail) == 0 {
			t.Errorf("red baseline %s names no test that must fail", r.Src)
		}
		if !strings.HasPrefix(r.Src, `extra\`) {
			t.Errorf("red baseline %s must come from extra\\ on the media", r.Src)
		}
		for _, v := range windowsNativeUnitVolumes {
			checkWindowsNativeUnitScript(t, r.Src, r.Binary, r.Args, v.Dir)
		}
	}
	qualifyAll := ""
	for _, line := range strings.Split(string(mk), "\n") {
		if strings.HasPrefix(line, "qualify-all:") {
			qualifyAll = line
		}
	}
	if !strings.Contains(string(mk), "\ntest-windows-unit-red:") || strings.Contains(qualifyAll, "test-windows-unit-red") {
		t.Errorf("Makefile must offer test-windows-unit-red outside qualify-all")
	}
	got := map[string]int{}
	for _, v := range windowsNativeUnitVolumes {
		got[v.Name] = v.Cluster
		if v.Cluster == 0 {
			if !strings.HasPrefix(v.Dir, `C:\LabQualification\`) {
				t.Errorf("the NTFS volume must be C:, got %s", v.Dir)
			}
			continue
		}
		volume := windowsReFSVolumeScript(v.Cluster)
		mount := fmt.Sprintf(`C:\LabQualification\refs%dk\`, v.Cluster/1024)
		for _, want := range []string{fmt.Sprintf("-FileSystem ReFS -AllocationUnitSize %d", v.Cluster), fmt.Sprintf("AllocationUnitSize -ne %d", v.Cluster), mount, "attach vdisk", "Where-Object Location -eq $vhd"} {
			if !strings.Contains(volume, want) {
				t.Errorf("%s volume script lacks %q", v.Name, want)
			}
		}
		if !strings.HasPrefix(v.Dir, mount) {
			t.Errorf("%s runs in %s, not on its VHDX at %s", v.Name, v.Dir, mount)
		}
	}
	if c, ok := got["NTFS"]; !ok || c != 0 || got["ReFS4K"] != 4096 || got["ReFS64K"] != 65536 {
		t.Errorf("native Windows unit tests must cover NTFS on C: and ReFS VHDX volumes with 4 KiB and 64 KiB clusters, got %v", got)
	}
}

func TestWindowsGoToolchainRecord(t *testing.T) {
	record := func(versions ...string) string {
		var b strings.Builder
		for i, name := range windowsGoToolchainBinaries {
			fmt.Fprintf(&b, "%s %s\r\n", name, versions[i%len(versions)])
		}
		return b.String()
	}
	version, err := checkWindowsGoToolchain(record("go1.26.6"))
	if err != nil || version != "go1.26.6" {
		t.Errorf("checkWindowsGoToolchain(all go1.26.6) = %q, %v", version, err)
	}
	for name, content := range map[string]string{
		"pre-POSIX RemoveAll": record("go1.24.8"),
		"mixed releases":      record("go1.26.6", "go1.26.0"),
		"missing binary":      strings.SplitN(record("go1.26.6"), "\n", 2)[1],
		"unordered version":   record("devel go1.27-abcdef"),
		"empty":               "",
	} {
		if version, err := checkWindowsGoToolchain(content); err == nil {
			t.Errorf("%s: checkWindowsGoToolchain accepted %q as %s", name, content, version)
		}
	}
	for _, u := range windowsNativeUnitTests {
		if !slices.Contains(windowsGoToolchainBinaries, u.Binary) {
			t.Errorf("go-toolchain.txt check does not cover %s", u.Binary)
		}
	}
	media, err := os.ReadFile("package_media.py")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range windowsGoToolchainBinaries {
		if !strings.Contains(string(media), `/ "`+name+`",`) {
			t.Errorf("package_media.py does not record %s in go-toolchain.txt", name)
		}
	}
}

func TestHostControlServerStartsSupervised(t *testing.T) {
	script := hostControlStartScript
	for _, selfMatching := range []string{"pgrep -f lc-hostctl", "pkill -f lc-hostctl", "nohup "} {
		if strings.Contains(script, selfMatching) {
			t.Errorf("host control start script uses %q; pgrep -f matches the sh -ec running this script, so the server was never started", selfMatching)
		}
	}
	for _, want := range []string{
		"systemd-run --unit=lc-hostctl-httpd --property=Restart=always /usr/bin/python3 /usr/local/bin/lc-hostctl-httpd.py",
		"systemctl is-active --quiet lc-hostctl-httpd.service",
		`socket.create_connection(("127.0.0.1", 19555), 1)`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("host control start script lacks %q:\n%s", want, script)
		}
	}
}

// TestLabSizedForUpstreamBackupTiming gives the Longhorn workers and the
// RustFS host (linux-1) enough vCPU to meet upstream backup timing, and the
// workers room for 2 GiB of V2 hugepages on top of their former 4 GiB.
func TestLabSizedForUpstreamBackupTiming(t *testing.T) {
	multi := LonghornMultiNodeTopology("linux-vm:test", "windows-vm:test", "alpine:3.20", "/tmp/qual.iso", "/tmp/lh.iso")
	for _, n := range MultiNodeLinuxNames {
		env := multi.Topology.Nodes[n].Env
		if env["QEMU_SMP"] != "8" {
			t.Errorf("%s QEMU_SMP=%s, want 8", n, env["QEMU_SMP"])
		}
	}
	for _, n := range LinuxWorkerNames {
		if got := multi.Topology.Nodes[n].Env["QEMU_MEMORY"]; got != "6144" {
			t.Errorf("%s QEMU_MEMORY=%s, want 6144 (4096 + 2048 MiB hugepages)", n, got)
		}
	}
	if MultiNodeTopologyRevision == "control-plane-linux-1-workers-linux-2-4" {
		t.Error("node sizing and disks changed; MultiNodeTopologyRevision must change so old checkpoints are not restored")
	}
}

// TestLinuxWorkersProvideV2DataEngine provisions what Longhorn's V2 data
// engine requires on each Linux worker: 1024 2 MiB hugepages before kubelet
// starts, the vfio/uio/nvme-tcp modules, and an unformatted block disk.
func TestLinuxWorkersProvideV2DataEngine(t *testing.T) {
	specs := LonghornMultiNodeSpecs()
	hasBlock := func(n string) bool {
		for _, d := range specs[n].Disks {
			if d.Name == LinuxBlockDiskName {
				return true
			}
		}
		return false
	}
	for _, n := range LinuxWorkerNames {
		if !hasBlock(n) {
			t.Errorf("%s has no %s disk", n, LinuxBlockDiskName)
		}
	}
	if hasBlock("linux-1") {
		t.Error("linux-1 is not a Longhorn worker and needs no V2 block disk")
	}
	script := linuxV2DataEngineHostScript
	for _, want := range []string{
		"vm.nr_hugepages = 1024",
		"sysctl -w vm.nr_hugepages=1024",
		"HugePages_Total: *1024$",
		"modprobe vfio_pci",
		"modprobe uio_pci_generic",
		"modprobe nvme_tcp",
		"/etc/modules-load.d/longhorn-v2.conf",
		"/etc/nvme/hostid",
		"/etc/nvme/hostnqn",
		`test "$(uname -r)" = "` + LinuxVMKernelRelease + `"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("V2 host script lacks %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "|| true") {
		t.Errorf("V2 host script must fail when a requirement cannot be met:\n%s", script)
	}
	if strings.Contains(script, string(LinuxBlockDiskName)) && strings.Contains(script, "mkfs") {
		t.Error("the V2 block disk must stay unformatted")
	}
	runner := testRunnerPodManifest(RobotRunnerPod, "linux-1", true, "runner:test", "engine:test")
	if !strings.Contains(runner, "- name: BLOCK_DEV_PATH\n      value: \"/dev/disk/by-id/virtio-lc-"+LinuxBlockDiskName+"\"") {
		t.Errorf("runner must point BLOCK_DEV_PATH at the V2 block disk:\n%s", runner)
	}
	media, err := os.ReadFile("package_media.py")
	if err != nil {
		t.Fatal(err)
	}
	// Production runs Ubuntu 24.04 with the 7.0 HWE kernel; the lab VM image
	// pins the same kernel (labcontainers images/ubuntu-single-nic/kernel.env),
	// whose linux-modules carries vfio-pci, uio_pci_generic and nvme-tcp.
	if LinuxVMKernelRelease != "7.0.0-44-generic" {
		t.Errorf("LinuxVMKernelRelease is %s; the lab must boot production's 7.0.0-44-generic", LinuxVMKernelRelease)
	}
	mk, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mk), "LABCONTAINERS_VM_IMAGE ?= labcontainers/vm-ubuntu:noble\n") {
		t.Error("the Linux VM image must be labcontainers/vm-ubuntu:noble")
	}
	if strings.Contains(script, "kernel-debs") || strings.Contains(string(media), "linux-modules-extra") {
		t.Error("the 7.0 kernel's linux-modules ships the V2 modules; nothing may stage linux-modules-extra")
	}
	if !strings.Contains(string(media), `"ubuntu:24.04"`) || !strings.Contains(string(media), "--snapshot {UBUNTU_ARCHIVE_SNAPSHOT}") || !strings.Contains(string(media), `UBUNTU_ARCHIVE_SNAPSHOT = "20261204T000000Z"`) {
		t.Error("host .debs must come from Ubuntu 24.04 at the VM image's archive snapshot")
	}
	if !strings.Contains(MultiNodeTopologyRevision, "-noble-k7.0.0-44-ntfs-datapath") {
		t.Errorf("the Linux VM image changed; MultiNodeTopologyRevision %q must change so 5.15 checkpoints are not restored", MultiNodeTopologyRevision)
	}
}

// TestWindowsWorkersOptOutOfV2DataEngine registers Windows workers with
// Longhorn's upstream V2 opt-out label through kubelet --node-labels.
func TestWindowsWorkersOptOutOfV2DataEngine(t *testing.T) {
	argv := windowsWorkerInstallArgs("windows-1", WindowsNodeIP)
	i := slices.Index(argv, "--kubelet-extra-args")
	if i < 0 || i+1 >= len(argv) {
		t.Fatalf("no --kubelet-extra-args in %v", argv)
	}
	extra := strings.Fields(argv[i+1])
	for _, want := range []string{"--node-ip=" + WindowsNodeIP, "--hostname-override=windows-1", "--node-labels=node.longhorn.io/disable-v2-data-engine=true"} {
		if !slices.Contains(extra, want) {
			t.Errorf("kubelet extra args %v lack %s", extra, want)
		}
	}
	src, err := os.ReadFile("suite_qualification_test.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "windowsWorkerInstallArgs(wn, winIP)") {
		t.Error("Windows join must use windowsWorkerInstallArgs")
	}
}

// TestRobotSuiteDeadlinesAndExclusions gives the suites that power-cycle VMs
// or move large backups 120 minutes, excludes tests by exact name only with a
// recorded reason, and keeps the go test timeout above the worst case.
func TestRobotSuiteDeadlinesAndExclusions(t *testing.T) {
	long := []string{"Backup", "RecurringJob", "InstanceManagerCrash", "NodeDrain"}
	var worst time.Duration
	for _, s := range coreRobotSuites {
		want := 75 * time.Minute
		if s.name == "RWXVolume" {
			want = 180 * time.Minute
		} else if slices.Contains(long, s.name) {
			want = 120 * time.Minute
		}
		if s.deadline != want {
			t.Errorf("%s deadline %v, want %v", s.name, s.deadline, want)
		}
		worst += s.deadline + robotExecMargin
	}
	worst += windowsRobotSuitesDeadline
	if robotStageBudget() < worst {
		t.Errorf("robot stage budget %v is below the worst case %v", robotStageBudget(), worst)
	}
	mk, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("-timeout %dh -run '^TestMixedClusterLonghornRobotSuites$$'", int(robotStageBudget().Hours()))
	if !strings.Contains(string(mk), want) {
		t.Errorf("Makefile test-robot must use %q", want)
	}
	if robotStageBudget()%time.Hour != 0 {
		t.Errorf("robot stage budget %v must be whole hours", robotStageBudget())
	}

	reason := robotExcludedTests["Backup"]["Test Backupstore With Existing Backups"]
	if !strings.Contains(reason, "s3://longhorn-test-backupstore") {
		t.Errorf("Backup exclusion must record why: %q", reason)
	}
	for _, s := range coreRobotSuites {
		args := s.robotArgs()
		excluded := robotExcludedTests[s.name]
		for name := range excluded {
			if !slices.Contains(args, "exclude_tests.ExcludeTests:"+name) {
				t.Errorf("%s args %v do not exclude %q", s.name, args, name)
			}
		}
		if len(excluded) == 0 && slices.Contains(args, "--prerunmodifier") {
			t.Errorf("%s excludes tests without a recorded reason: %v", s.name, args)
		}
		for _, tag := range robotDestructiveTags {
			if !slices.Contains(args, tag) {
				t.Errorf("%s args %v lack destructive-tag exclusion %s", s.name, args, tag)
			}
		}
	}
}

// checkWindowsNativeUnitScript: Go's os.TempDir calls GetTempPath2, which
// returns C:\Windows\SystemTemp to SYSTEM whatever TMP says, so a test binary
// run by the SYSTEM exec channel never touches the volume under test. The
// script must run it as a local user with TMP and TEMP on dir, check that the
// user's temp path is dir, and pass every flag double-quoted so cmd.exe does
// not read ^ or | in a -test.run pattern.
func checkWindowsNativeUnitScript(t *testing.T, src, binary string, args []string, dir string) {
	t.Helper()
	script := windowsNativeUnitScript(src, binary, args, dir)
	for _, want := range []string{
		"Copy-Item ($lh + '" + src + "') C:\\LabQualification\\" + binary + " -Force",
		"set \"TMP=" + dir + "\"",
		"set \"TEMP=" + dir + "\"",
		"[IO.Path]::GetTempPath()",
		"Register-ScheduledTask -TaskName $task -Action $action -User $user -Password $password",
		"C:\\LabQualification\\" + binary + " \"" + strings.Join(args, "\" \"") + "\" >",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("%s on %s: script lacks %q:\n%s", binary, dir, want, script)
		}
	}
	if strings.Contains(script, "& C:\\LabQualification\\"+binary) {
		t.Errorf("%s on %s runs the test binary as SYSTEM, whose temp directory is always C:\\Windows\\SystemTemp:\n%s", binary, dir, script)
	}
}

// Windows replicas keep the default data path, C:\var\lib\longhorn on the
// system NTFS volume; the lab adds no dedicated replica disk. ReFS with 4 KiB
// and 64 KiB clusters is covered by the native unit stage's VHDX volumes.
func TestWindowsReplicaDiskIsTheDefaultNTFSDataPath(t *testing.T) {
	for name, ext := range LonghornMultiNodeSpecs() {
		if !strings.HasPrefix(name, "windows") {
			continue
		}
		if len(ext.GetDisks()) != 0 {
			t.Errorf("%s has extra disks %v; Windows replicas use the default NTFS data path", name, ext.GetDisks())
		}
	}
	prep := windowsReplicaDataPathScript()
	if !strings.Contains(prep, `C:\var\lib\longhorn`) || strings.Contains(prep, "Add-PartitionAccessPath") || strings.Contains(prep, "Format-Volume") {
		t.Errorf("Windows node preparation must create C:\\var\\lib\\longhorn on the system volume and format or mount nothing:\n%s", prep)
	}
	if !strings.Contains(MultiNodeTopologyRevision, "-ntfs-datapath") {
		t.Errorf("the Windows disks changed; MultiNodeTopologyRevision %q must change so checkpoints with the dedicated ReFS disk are not restored", MultiNodeTopologyRevision)
	}
}

// TestWindowsAddonUpstreamImagesMatchChart keeps the Windows add-on on the
// upstream images the forks' chart ships. The lab imports only the chart's
// images, and the add-on's Windows managers create share managers, backing
// image managers and support bundles from the images it names.
func TestWindowsAddonUpstreamImagesMatchChart(t *testing.T) {
	longhornRepo := siblingRepo(t, "LONGHORN_REPO", "forks-longhorn")
	list, err := os.ReadFile(filepath.Join(longhornRepo, "deploy", "longhorn-images.txt"))
	if err != nil {
		t.Fatal(err)
	}
	shipped := map[string]bool{}
	for _, img := range strings.Fields(string(list)) {
		shipped[img] = true
	}
	raw, err := os.ReadFile(filepath.Join(longhornRepo, "deploy", "longhorn-windows-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	named := regexp.MustCompile(`longhornio/(longhorn-share-manager|backing-image-manager|support-bundle-kit|longhorn-ui|longhorn-manager|longhorn-engine|longhorn-instance-manager):[A-Za-z0-9_.-]+`).FindAllString(string(raw), -1)
	if len(named) == 0 {
		t.Fatal("deploy/longhorn-windows-v1.yaml names no upstream Longhorn images")
	}
	for _, img := range named {
		if !shipped[img] {
			t.Errorf("deploy/longhorn-windows-v1.yaml names %s, which deploy/longhorn-images.txt does not ship", img)
		}
	}
}

func TestSplitHelmImageRef(t *testing.T) {
	reg, repo, tag := splitHelmImageRef(t, "ghcr.io/appmana/longhorn-manager:lab-2")
	if reg != "ghcr.io" || repo != "appmana/longhorn-manager" || tag != "lab-2" {
		t.Fatalf("unexpected ghcr split: reg=%q repo=%q tag=%q", reg, repo, tag)
	}
	reg, repo, tag = splitHelmImageRef(t, "longhornio/longhorn-ui:v1.13.1")
	if reg != "docker.io" || repo != "longhornio/longhorn-ui" || tag != "v1.13.1" {
		t.Fatalf("unexpected dockerhub split: reg=%q repo=%q tag=%q", reg, repo, tag)
	}
}
