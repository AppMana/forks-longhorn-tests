package labcontainers

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/appmana/labcontainers/pkg/client"
	"github.com/distribution/reference"
)

func syncLocalTestTreesToRunners(t *testing.T, h *labExecHelper) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, relRoot := range []string{"e2e", "manager/integration/tests"} {
		localRoot := filepath.Join("..", relRoot)
		err := filepath.WalkDir(localRoot, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "__pycache__" || d.Name() == ".pytest_cache" {
					return filepath.SkipDir
				}
				return nil
			}
			rel, err := filepath.Rel("..", p)
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			hdr.Name = filepath.ToSlash(rel)
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			_, err = tw.Write(data)
			return err
		})
		if err != nil {
			t.Fatalf("archive %s: %v", localRoot, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	payload := buf.Bytes()
	for _, node := range []string{"linux-1", PytestRunnerNode} {
		if err := h.lab.Node(node).Put(h.ctx, "/tmp/lh-tests-sync.tar.gz", 0644, payload); err != nil {
			t.Fatalf("upload synced test tree to %s: %v", node, err)
		}
		h.run(node, 2*time.Minute, "sh", "-ec", "mkdir -p /opt/longhorn-tests && tar -xzf /tmp/lh-tests-sync.tar.gz -C /opt/longhorn-tests && rm -f /tmp/lh-tests-sync.tar.gz")
	}
}

func restoreCleanLH1130IfRequested(t *testing.T, h *labExecHelper, meta savedMultiNodeSession) {
	t.Helper()
	if os.Getenv("LABCONTAINERS_RESTORE_CLEAN") != "1" {
		return
	}
	t.Logf("restoring clean lh-1130-ready checkpoint from %s", meta.LH1130CheckpointDir)
	h.restoreAllVMs(meta.LH1130CheckpointDir)
	h.waitAllK8sNodesReady(5 * time.Minute)
	waitLonghornAllNodesAndRunnerReady(t, h)
}

func saveSuiteReport(t *testing.T, h *labExecHelper, stateDir, subdir, srcExpr, destName string) {
	t.Helper()
	outDir := filepath.Join(filepath.Clean(stateDir), "reports", subdir)
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Logf("mkdir report dir %s: %v", outDir, err)
		return
	}
	r := h.execRaw("linux-1", 30*time.Second, "sh", "-ec", srcExpr)
	if r.GetExitCode() == 0 && len(r.GetStdout()) > 0 {
		_ = os.WriteFile(filepath.Join(outDir, destName), r.GetStdout(), 0644)
	}
}

func attachSavedMultiNodeSession(t *testing.T, timeout time.Duration) (context.Context, context.CancelFunc, *labExecHelper, savedMultiNodeSession) {
	t.Helper()
	stateDir := os.Getenv("LABCONTAINERS_STATE_DIR")
	if stateDir == "" {
		t.Skip("set LABCONTAINERS_STATE_DIR containing multinode-session.json to run multi-node suite qualification")
	}
	raw, err := os.ReadFile(multiNodeSessionFile(stateDir))
	if err != nil {
		if os.IsNotExist(err) {
			t.Skipf("multinode-session.json not found in %s; run TestProvisionMultiNodeMixedCluster first", stateDir)
		}
		t.Fatal(err)
	}
	var meta savedMultiNodeSession
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	if !meta.Ready && os.Getenv("LABCONTAINERS_CLEANUP_MULTINODE") != "1" && os.Getenv("LABCONTAINERS_EXEC_NODE") == "" && os.Getenv("LABCONTAINERS_UNIT_BINARY") == "" {
		t.Fatalf("session %s in %s did not finish provisioning; run make clean-session and make provision", meta.SessionID, stateDir)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	c, err := client.Dial(ctx, meta.Socket)
	if err != nil {
		cancel()
		t.Fatalf("dial labd socket %s: %v", meta.Socket, err)
	}
	lab, err := c.Resume(ctx, meta.SessionID)
	if err != nil {
		_ = c.Close()
		cancel()
		t.Fatalf("resume session %s: %v", meta.SessionID, err)
	}
	if err := lab.Keep(ctx, 18*time.Hour); err != nil {
		_ = c.Close()
		cancel()
		t.Fatalf("extend kept session %s: %v", meta.SessionID, err)
	}
	t.Cleanup(func() {
		_ = c.Close()
		cancel()
	})
	h := &labExecHelper{t: t, ctx: ctx, c: c, lab: lab}
	h.dumpDiagnosticsOnFailure(stateDir)
	return ctx, cancel, h, meta
}

// robotDestructiveTags exclude cases that uninstall or upgrade Longhorn or
// delete Kubernetes nodes. The lab installs Longhorn from manifests once per
// checkpoint, and the upgrade from v1.12.2 has its own stage.
var robotDestructiveTags = []string{"-e", "uninstall", "-e", "upgrade", "-e", "node-delete"}

type robotSuite struct {
	name     string
	args     []string
	deadline time.Duration
}

// robotExcludedTests lists, per suite, tests removed by exact name and why.
var robotExcludedTests = map[string]map[string]string{
	"Backup": {
		"Test Backupstore With Existing Backups": "reads backups, a backing image backup and a system backup preloaded in upstream's private s3://longhorn-test-backupstore bucket with the host-provider-cred-secret AWS credentials; the isolated lab has no equivalent store or credentials",
	},
}

var coreRobotSuites = []robotSuite{
	{"BasicCore", []string{"-s", "test_basic", "-i", "coretest"}, 75 * time.Minute},
	{"PersistentVolumeClaim", []string{"-s", "test_persistentvolumeclaim"}, 75 * time.Minute},
	{"CSI", []string{"-s", "test_csi"}, 75 * time.Minute},
	{"CSISnapshotter", []string{"-s", "test_csi_snapshotter"}, 75 * time.Minute},
	{"Snapshot", []string{"-s", "test_snapshot"}, 75 * time.Minute},
	{"CloningCore", []string{"-s", "test_cloning", "-i", "coretest"}, 75 * time.Minute},
	{"Backup", []string{"-s", "test_backup"}, 120 * time.Minute},
	{"ExpansionCore", []string{"-s", "test_expansion", "-i", "coretest"}, 75 * time.Minute},
	{"HA", []string{"-s", "test_ha"}, 75 * time.Minute},
	{"RWXVolume", []string{"-s", "test_rwx_volume"}, 180 * time.Minute},
	{"RecurringJob", []string{"-s", "test_recurringjob"}, 120 * time.Minute},
	{"Orphan", []string{"-s", "test_orphan"}, 75 * time.Minute},
	{"EncryptedVolumeCore", []string{"-s", "test_encrypted_volume", "-i", "coretest"}, 75 * time.Minute},
	{"SupportBundle", []string{"-s", "test_support_bundle"}, 75 * time.Minute},
	{"Tagging", []string{"-s", "test_tagging"}, 75 * time.Minute},
	{"InstanceManagerCrash", []string{"-s", "instance_manager_crash", "-e", "v2"}, 120 * time.Minute},
	{"NodeDrain", []string{"-s", "node_drain"}, 120 * time.Minute},
}

func (s robotSuite) robotArgs() []string {
	args := slices.Clone(s.args)
	for _, name := range slices.Sorted(maps.Keys(robotExcludedTests[s.name])) {
		args = append(args, "--prerunmodifier", "exclude_tests.ExcludeTests:"+name)
	}
	return append(args, robotDestructiveTags...)
}

// robotExecMargin is the time runRobotCommand allows past a suite deadline
// for Robot's SIGINT shutdown and report collection.
const robotExecMargin = 5 * time.Minute

// windowsRobotSuitesDeadline covers WindowsV1FullTopology and
// WindowsV1LinuxMixedReplicaTopology with their exec margins.
const windowsRobotSuitesDeadline = 90*time.Minute + 30*time.Minute + 2*robotExecMargin

// robotStageBudget is the worst case of every suite running to its deadline,
// rounded up to whole hours, plus an hour for the clean restore and teardown.
func robotStageBudget() time.Duration {
	worst := windowsRobotSuitesDeadline
	for _, s := range coreRobotSuites {
		worst += s.deadline + robotExecMargin
	}
	return (worst+time.Hour-1)/time.Hour*time.Hour + time.Hour
}

// robotStopGrace is how long Robot gets after a SIGINT to stop before the
// next signal. Robot stops gracefully on the first SIGINT only if the running
// keyword lets the ExecutionFailed it raises through; e2e library retry loops
// that catch Exception swallow it and keep waiting. The second SIGINT raises
// SystemExit, which they do not catch. SIGKILL follows a grace later.
const robotStopGrace = 120 * time.Second

// robotCommand runs one Robot invocation inside the runner Pod with its own
// report directory. Robot gets SIGINT at the deadline so it stops gracefully
// and still writes output.xml; the console log is kept in the report.
func robotCommand(name, topology string, duration time.Duration, robotArgs ...string) string {
	return fmt.Sprintf(`k0s kubectl exec -n default %s -- sh -c '%s'`,
		RobotRunnerPod, robotScript("/tmp/test-report/"+name, topology, duration, robotStopGrace, robotArgs...))
}

// robotScript is the shell script robotCommand runs in the runner Pod. It
// contains no single quotes, so robotCommand can wrap it in them.
func robotScript(dir, topology string, duration, grace time.Duration, robotArgs ...string) string {
	quoted := make([]string, 0, len(robotArgs))
	for _, a := range robotArgs {
		quoted = append(quoted, shellQuote(a))
	}
	// timeout(1) runs run.sh in its own process group, led by timeout, and
	// ignores SIGINT itself once it has sent the first one, so the second
	// SIGINT goes to that group.
	return fmt.Sprintf(
		`rm -rf %[1]s && mkdir -p %[1]s && { MANAGED_K8S_CLUSTER=false LABCONTAINERS_NODE_NAMES=linux-1,linux-2,linux-3,linux-4,windows-1,windows-2 LONGHORN_TEST_TOPOLOGY=%[2]s timeout --preserve-status --signal=INT --kill-after=%[3]d %[4]d ./run.sh -d %[1]s -v KUBELET_ROOT_DIR:%[5]s %[6]s >%[1]s/console.log 2>&1 & t=$!; `+
			`{ trap "kill \$s 2>/dev/null; exit 0" TERM; sleep %[7]d & s=$!; wait $s; kill -s INT -- -$t; } >/dev/null 2>&1 & w=$!; `+
			`wait $t; rc=$?; kill $w 2>/dev/null; wait $w; }; tail -n 200 %[1]s/console.log; exit $rc`,
		dir, topology, int(2*grace.Seconds()), int(duration.Seconds()), K0sLinuxKubeletRoot, strings.Join(quoted, " "), int((duration + grace).Seconds()),
	)
}

func shellQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `'`, `'"'"'`) + `"`
}

func runRobotCommand(t *testing.T, h *labExecHelper, meta savedMultiNodeSession, name, topology string, duration time.Duration, robotArgs ...string) {
	t.Helper()
	// Ensure no VM was left powered off by an earlier timed-out suite before starting the next suite.
	var stoppedVMs []string
	for _, vm := range MultiNodeLinuxNames {
		if r := h.execRaw(vm, 10*time.Second, "true"); r.GetExitCode() != 0 {
			stoppedVMs = append(stoppedVMs, vm)
		}
	}
	for _, vm := range MultiNodeWindowsNames {
		if r := h.execRaw(vm, 15*time.Second, "cmd.exe", "/c", "ver"); r.GetExitCode() != 0 {
			stoppedVMs = append(stoppedVMs, vm)
		}
	}
	if len(stoppedVMs) > 0 {
		t.Logf("restarting powered-off VMs %v before robot suite %s", stoppedVMs, name)
		h.startAllVMs(stoppedVMs, "before robot suite "+name)
		for _, vm := range stoppedVMs {
			if slices.Contains(MultiNodeLinuxNames, vm) {
				_ = h.execRaw(vm, 30*time.Second, "sh", "-ec", "/usr/local/sbin/lab-net-up.sh || true")
			}
		}
		h.waitAllK8sNodesReady(5 * time.Minute)
	}
	_ = h.execRaw("linux-1", 45*time.Second, "sh", "-ec", `
k0s kubectl -n longhorn-system delete orphans.longhorn.io --all --ignore-not-found --wait=true >/dev/null 2>&1 || true
k0s kubectl -n default delete volumesnapshots.snapshot.storage.k8s.io --all --ignore-not-found --wait=true >/dev/null 2>&1 || true
`)
	ensureLinuxWorkerDefaultDiskHeadroom(h)
	start := time.Now()
	r := h.execRaw("linux-1", duration+robotExecMargin, "sh", "-ec", robotCommand(name, topology, duration, robotArgs...))
	t.Logf("robot %s (%s) %v output:\n%s\n%s", name, topology, robotArgs, r.GetStdout(), r.GetStderr())
	dir := "/tmp/test-report/" + name
	saveSuiteReport(t, h, meta.StateDir, "robot", "cat "+dir+"/output.xml", name+"-output.xml")
	saveSuiteReport(t, h, meta.StateDir, "robot", "cat "+dir+"/console.log", name+"-console.log")
	if r.GetExitCode() != 0 {
		collectSuiteEvidence(h, meta.StateDir, name, start)
		t.Fatalf("robot %s (%s) %v failed with exit %d", name, topology, robotArgs, r.GetExitCode())
	}
}

// TestMixedClusterLonghornRobotSuites executes Longhorn's Robot Framework E2E
// suites (both Windows V1 / mixed-replica topologies and core upstream Linux
// regression & resilience suites) on the live 5-node mixed Windows+Linux cluster.
func TestMixedClusterLonghornRobotSuites(t *testing.T) {
	if os.Getenv("LABCONTAINERS_RUN_ROBOT") != "1" {
		t.Skip("set LABCONTAINERS_RUN_ROBOT=1 to run the Robot E2E suites on the mixed cluster")
	}
	_, _, h, meta := attachSavedMultiNodeSession(t, robotStageBudget())
	restoreCleanLH1130IfRequested(t, h, meta)
	syncLocalTestTreesToRunners(t, h)
	stopCtl := h.startHostControlPoller()
	defer stopCtl()

	if customArgs := os.Getenv("LABCONTAINERS_ROBOT_ARGS"); customArgs != "" {
		top := os.Getenv("LABCONTAINERS_ROBOT_TOPOLOGY")
		if top == "" {
			top = "linux"
		}
		r := h.execRaw("linux-1", 45*time.Minute, "sh", "-ec", fmt.Sprintf(
			`k0s kubectl exec -n default longhorn-test-runner -- sh -ec 'MANAGED_K8S_CLUSTER=false LABCONTAINERS_NODE_NAMES=linux-1,linux-2,linux-3,linux-4,windows-1,windows-2 LONGHORN_TEST_TOPOLOGY=%s HOST_PROVIDER=labcontainers LABCONTAINERS_HOST_CONTROL_URL=http://192.0.2.10:19555 ./run.sh %s'`,
			top, customArgs,
		))
		t.Logf("custom robot (%s) %s:\n%s\n%s", top, customArgs, r.GetStdout(), r.GetStderr())
		if r.GetExitCode() != 0 {
			t.Fatalf("custom robot failed with exit %d", r.GetExitCode())
		}
		return
	}

	suiteFilter := map[string]bool{}
	if rawFilter := strings.TrimSpace(os.Getenv("LABCONTAINERS_ROBOT_SUITES")); rawFilter != "" {
		for _, part := range strings.Split(rawFilter, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				suiteFilter[trimmed] = true
			}
		}
	}
	shouldRunSuite := func(name string) bool {
		return len(suiteFilter) == 0 || suiteFilter[name]
	}

	if shouldRunSuite("WindowsV1FullTopology") {
		t.Run("WindowsV1FullTopology", func(t *testing.T) {
			h := h.forT(t)
			runRobotCommand(t, h, meta, "WindowsV1FullTopology", "full", 90*time.Minute, "-s", "test_windows_v1", "-i", "coretest")
		})
	}

	if shouldRunSuite("WindowsV1LinuxMixedReplicaTopology") {
		t.Run("WindowsV1LinuxMixedReplicaTopology", func(t *testing.T) {
			h := h.forT(t)
			runRobotCommand(t, h, meta, "WindowsV1LinuxMixedReplicaTopology", "linux-mixed-replicas", 30*time.Minute, "-s", "test_windows_v1", "-t", "Test Linux Engine With Linux And Windows Replicas")
		})
	}

	for _, sc := range coreRobotSuites {
		sc := sc
		if !shouldRunSuite(sc.name) {
			continue
		}
		t.Run(sc.name, func(t *testing.T) {
			h := h.forT(t)
			runRobotCommand(t, h, meta, sc.name, "linux", sc.deadline, sc.robotArgs()...)
		})
	}
}

// TestMixedClusterPytestIntegrationSuite executes Longhorn's Python manager
// integration test suite (manager/integration/tests/) against the live 5-node
// mixed Windows+Linux cluster.
func TestMixedClusterPytestIntegrationSuite(t *testing.T) {
	if os.Getenv("LABCONTAINERS_RUN_PYTEST") != "1" {
		t.Skip("set LABCONTAINERS_RUN_PYTEST=1 to run the pytest integration suite on the mixed cluster")
	}
	_, _, h, meta := attachSavedMultiNodeSession(t, 8*time.Hour)
	restoreCleanLH1130IfRequested(t, h, meta)
	syncLocalTestTreesToRunners(t, h)

	if customExpr := os.Getenv("LABCONTAINERS_PYTEST_ARGS"); customExpr != "" {
		cmd := fmt.Sprintf(`
k0s kubectl exec -n default longhorn-pytest-runner -- sh -ec '
  cd /manager/integration/tests && \
  MANAGED_K8S_CLUSTER=false \
  LONGHORN_BACKUPSTORE_POLL_INTERVAL=5 \
  LONGHORN_BACKUPSTORES="s3://backupbucket@us-east-1/backupstore\$rustfs-secret, nfs://longhorn-test-nfs-svc.default:/opt/backupstore" \
  pytest %s
'`, customExpr)
		r := h.execRaw("linux-1", 60*time.Minute, "sh", "-ec", cmd)
		t.Logf("pytest output:\n%s\n%s", r.GetStdout(), r.GetStderr())
		if r.GetExitCode() != 0 {
			t.Fatalf("pytest failed with exit %d", r.GetExitCode())
		}
		return
	}

	// Coretest is upstream's CI selection (manager/integration/deploy/test.yaml
	// "-m coretest"); RWX and Orphan run their whole files.
	pytestGroups := []struct {
		name    string
		expr    string
		timeout time.Duration
	}{
		{"Coretest", "-v --reruns 1 --reruns-delay 5 --junitxml=/tmp/test-report/pytest-coretest.xml -m coretest", 4 * time.Hour},
		{"RWX", "-v --reruns 1 --reruns-delay 5 --junitxml=/tmp/test-report/pytest-rwx.xml test_rwx.py", 90 * time.Minute},
		{"Orphan", "-v --reruns 1 --reruns-delay 5 --junitxml=/tmp/test-report/pytest-orphan.xml test_orphan.py", 90 * time.Minute},
	}
	groupFilter := strings.TrimSpace(os.Getenv("LABCONTAINERS_PYTEST_GROUP"))
	for _, pg := range pytestGroups {
		pg := pg
		if groupFilter != "" && !strings.EqualFold(pg.name, groupFilter) {
			continue
		}
		t.Run(pg.name, func(t *testing.T) {
			h := h.forT(t)
			_ = h.execRaw("linux-1", 30*time.Second, "sh", "-ec", "k0s kubectl -n longhorn-system delete orphans.longhorn.io --all --ignore-not-found --wait=true >/dev/null 2>&1 || true")
			logFile := "/tmp/test-report/pytest-" + strings.ToLower(pg.name) + ".log"
			cmd := fmt.Sprintf(`
k0s kubectl exec -n default longhorn-pytest-runner -- sh -c '
  mkdir -p /tmp/test-report
  cd /manager/integration/tests || exit 1
  MANAGED_K8S_CLUSTER=false \
  LONGHORN_BACKUPSTORE_POLL_INTERVAL=5 \
  LONGHORN_BACKUPSTORES="s3://backupbucket@us-east-1/backupstore\$rustfs-secret, nfs://longhorn-test-nfs-svc.default:/opt/backupstore" \
  pytest %s >%s 2>&1
  rc=$?
  grep -E "::.* (PASSED|FAILED|ERROR|SKIPPED|RERUN)|^=+ " %s || true
  if [ "$rc" -ne 0 ]; then
    echo "=== FAILURE TAIL (%s) ==="
    tail -n 160 %s || true
  fi
  exit "$rc"
'`, pg.expr, logFile, logFile, logFile, logFile)
			r := h.execRaw("linux-1", pg.timeout, "sh", "-ec", cmd)
			t.Logf("pytest (%s) output:\n%s\n%s", pg.name, r.GetStdout(), r.GetStderr())
			saveSuiteReport(t, h, meta.StateDir, "pytest", "k0s kubectl exec -n default "+PytestRunnerPod+" -- cat /tmp/test-report/pytest-"+strings.ToLower(pg.name)+".xml", pg.name+".xml")
			if r.GetExitCode() != 0 {
				t.Fatalf("pytest (%s) failed with exit %d", pg.name, r.GetExitCode())
			}
		})
	}
}

// TestMixedClusterWindowsV1ExtendedLifecycleAndChaos validates Windows V1
// BackingImage replicas (raw & qcow2, 4 KiB partial-cluster writes, snapshot
// checksum parity, bidirectional Linux <-> Windows BackingImage rebuilds,
// noschedule/windows taint/toleration, and encrypted BackingImage rejection),
// snapshots, snapshot revert & purge, S3 backup & restore to a new Windows PVC,
// CSI PVC-to-PVC cloning, kubectl drain Windows pod failover (windows-1 -> windows-2),
// and abrupt KVM VM crash recovery (windows-1.Crash() and linux-2.Crash()).
func TestMixedClusterWindowsV1ExtendedLifecycleAndChaos(t *testing.T) {
	if os.Getenv("LABCONTAINERS_RUN_WINDOWS_EXTENDED") != "1" {
		t.Skip("set LABCONTAINERS_RUN_WINDOWS_EXTENDED=1 to run extended Windows V1 lifecycle & chaos tests")
	}
	ctx, _, h, meta := attachSavedMultiNodeSession(t, 90*time.Minute)
	restoreCleanLH1130IfRequested(t, h, meta)

	// 0. Windows LHSTOR Ring-0 StorPort DirectLease (1-Replica Local RW, 2-Replica HA, Concurrent Multi-Disk I/O & RO/WORM)
	t.Run("WindowsLHSTORRing0DirectLeaseAndMultiVolumeConcurrency", func(t *testing.T) {
		h := h.forT(t)
		h.run("linux-1", 2*time.Minute, "sh", "-ec", `
for wn in windows-1 windows-2; do
  im_pod=$(k0s kubectl -n longhorn-system get pods --field-selector "spec.nodeName=${wn}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | grep '^instance-manager-' | head -n1)
  [ -n "$im_pod" ] || { echo "missing Windows instance-manager pod on ${wn}" >&2; exit 1; }
  k0s kubectl -n longhorn-system exec "$im_pod" -- powershell.exe -NoProfile -NonInteractive -Command '
    $ErrorActionPreference = "Stop"
    $dp = Join-Path $env:CONTAINER_SANDBOX_MOUNT_POINT "usr\local\bin\lh-dataplane-rs.exe"
    if (-not (Test-Path $dp)) { $dp = "C:\var\lib\longhorn\lhstor-driver\lh-dataplane-rs.exe" }
    $ping = & $dp ping | ConvertFrom-Json
    if (-not $ping.ok -or -not $ping.kernel_driver_ready) {
      throw "Expected lhstor.sys kernel_driver_ready=true on $env:COMPUTERNAME, got: $($ping | ConvertTo-Json -Compress)"
    }
    Write-Output "LHSTOR_PING_OK:$($env:COMPUTERNAME)"
  '
done
`)

		h.run("linux-1", 10*time.Minute, "sh", "-ec", `
cleanup_lhstor() {
  k0s kubectl -n default delete pod/pod-lhstor-multi pod/pod-lhstor-ro pvc/pvc-lhstor-1rep pvc/pvc-lhstor-2rep --ignore-not-found --wait=true >/dev/null 2>&1 || true
  k0s kubectl delete sc sc-lhstor-1rep sc-lhstor-2rep --ignore-not-found >/dev/null 2>&1 || true
}
trap cleanup_lhstor EXIT

cat <<'EOF' | k0s kubectl apply -f -
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: sc-lhstor-1rep
provisioner: driver.longhorn.io
allowVolumeExpansion: true
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
parameters:
  numberOfReplicas: "1"
  dataLocality: "strict-local"
  dataEngine: "v1"
  fsType: "ntfs"
allowedTopologies:
- matchLabelExpressions:
  - key: kubernetes.io/os
    values: [windows]
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: sc-lhstor-2rep
provisioner: driver.longhorn.io
allowVolumeExpansion: true
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
parameters:
  numberOfReplicas: "2"
  dataLocality: "best-effort"
  dataEngine: "v1"
  fsType: "ntfs"
allowedTopologies:
- matchLabelExpressions:
  - key: kubernetes.io/os
    values: [windows]
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-lhstor-1rep
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: sc-lhstor-1rep
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-lhstor-2rep
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: sc-lhstor-2rep
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: pod-lhstor-multi
  namespace: default
spec:
  terminationGracePeriodSeconds: 1
  nodeSelector:
    kubernetes.io/hostname: windows-1
  containers:
  - name: app
    image: mcr.microsoft.com/windows/servercore:ltsc2022
    imagePullPolicy: Never
    command: ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command"]
    args: ["Start-Sleep -Seconds 3600"]
    volumeMounts:
    - name: v1
      mountPath: C:\mnt\v1
    - name: v2
      mountPath: C:\mnt\v2
  volumes:
  - name: v1
    persistentVolumeClaim:
      claimName: pvc-lhstor-1rep
  - name: v2
    persistentVolumeClaim:
      claimName: pvc-lhstor-2rep
EOF

k0s kubectl -n default wait --for=condition=Ready pod/pod-lhstor-multi --timeout=240s
k0s kubectl -n default exec pod-lhstor-multi -- powershell.exe -NoProfile -NonInteractive -Command '
$ErrorActionPreference = "Stop"
$buf = New-Object byte[] (4 * 1024 * 1024)
(New-Object System.Random 7).NextBytes($buf)

# First-touch write + disk flush (allocates clusters & sets LHAM 4 KiB bitmap),
# followed by in-place overwrite + disk flush (hits Ring-0 LhStorDirectWorkerThread DirectWrite!),
# followed by unbuffered FILE_FLAG_NO_BUFFERING readback (hits Ring-0 DirectRead!)
$wt = [System.IO.FileOptions]::WriteThrough
$fs1 = New-Object System.IO.FileStream("C:\mnt\v1\a.bin", [System.IO.FileMode]::Create, [System.IO.FileAccess]::ReadWrite, [System.IO.FileShare]::ReadWrite, 65536, $wt)
$fs1.Write($buf, 0, $buf.Length)
$fs1.Flush($true)
$fs1.Position = 0
$fs1.Write($buf, 0, $buf.Length)
$fs1.Flush($true)
$fs1.Close()

$fs2 = New-Object System.IO.FileStream("C:\mnt\v2\b.bin", [System.IO.FileMode]::Create, [System.IO.FileAccess]::ReadWrite, [System.IO.FileShare]::ReadWrite, 65536, $wt)
$fs2.Write($buf, 0, $buf.Length)
$fs2.Flush($true)
$fs2.Close()

$noBuf = [System.IO.FileOptions]0x20000000
foreach ($p in @("C:\mnt\v1\a.bin", "C:\mnt\v2\b.bin")) {
  $fr = New-Object System.IO.FileStream($p, [System.IO.FileMode]::Open, [System.IO.FileAccess]::Read, [System.IO.FileShare]::ReadWrite, 65536, $noBuf)
  $rb = New-Object byte[] $buf.Length
  $got = $fr.Read($rb, 0, $rb.Length)
  $fr.Close()
  if ($got -ne $buf.Length) { throw "Short unbuffered read on ${p}: $got" }
}
$h1 = (Get-FileHash -Path "C:\mnt\v1\a.bin" -Algorithm SHA256).Hash
$h2 = (Get-FileHash -Path "C:\mnt\v2\b.bin" -Algorithm SHA256).Hash
if ($h1 -ne $h2) { throw "SHA256 mismatch $h1 != $h2" }
Write-Output "MULTI_IO_OK:$h1"
'

pv1=$(k0s kubectl -n default get pvc pvc-lhstor-1rep -o jsonpath='{.spec.volumeName}')
pv2=$(k0s kubectl -n default get pvc pvc-lhstor-2rep -o jsonpath='{.spec.volumeName}')
im_pod=$(k0s kubectl -n longhorn-system get pods --field-selector "spec.nodeName=windows-1" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | grep '^instance-manager-' | head -n1)
enc_ps=$(cat <<PS | iconv -f UTF-8 -t UTF-16LE | base64 -w0
\$ErrorActionPreference = 'Stop'
\$dp = Join-Path \$env:CONTAINER_SANDBOX_MOUNT_POINT 'usr\local\bin\lh-dataplane-rs.exe'
if (-not (Test-Path \$dp)) { \$dp = Join-Path \$env:CONTAINER_SANDBOX_MOUNT_POINT 'bin\lh-dataplane-rs.exe' }
if (-not (Test-Path \$dp)) { \$dp = 'C:\var\lib\longhorn\lhstor-driver\lh-dataplane-rs.exe' }
\$st = (& \$dp status | ConvertFrom-Json).stats
\$s1 = \$st | Where-Object { \$_.volume_name -eq '${pv1}' } | Select-Object -First 1
\$s2 = \$st | Where-Object { \$_.volume_name -eq '${pv2}' } | Select-Object -First 1
if (-not \$s1 -or \$s1.mode -ne 'direct_lease_1rep' -or -not \$s1.direct_read_enabled -or -not \$s1.direct_write_enabled -or \$s1.kernel_direct_writes -lt 1 -or \$s1.kernel_direct_reads -lt 1) {
  throw "Expected 1rep direct_lease_1rep with kernel_direct_writes>=1 & kernel_direct_reads>=1, got: \$(\$s1 | ConvertTo-Json -Compress)"
}
if (-not \$s2 -or (\$s2.mode -notlike 'direct_lease_ha*' -and \$s2.mode -ne 'direct_lease_1rep') -or -not \$s2.direct_read_enabled -or \$s2.kernel_direct_reads -lt 1) {
  throw "Expected 2rep direct_lease_ha* with direct_read_enabled=true & kernel_direct_reads>=1, got: \$(\$s2 | ConvertTo-Json -Compress)"
}
Write-Output "DIRECT_LEASE_VERIFIED:1rep_writes=\$(\$s1.kernel_direct_writes),1rep_reads=\$(\$s1.kernel_direct_reads),2rep_mode=\$(\$s2.mode),2rep_reads=\$(\$s2.kernel_direct_reads)"
PS
)
k0s kubectl -n longhorn-system exec "$im_pod" -- powershell.exe -NoProfile -NonInteractive -EncodedCommand "$enc_ps"

# Test RO / WORM volume mount enforcement on pvc-lhstor-1rep
k0s kubectl -n default delete pod/pod-lhstor-multi --wait=true
cat <<'EOF' | k0s kubectl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: pod-lhstor-ro
  namespace: default
spec:
  terminationGracePeriodSeconds: 1
  nodeSelector:
    kubernetes.io/hostname: windows-1
  containers:
  - name: app
    image: mcr.microsoft.com/windows/servercore:ltsc2022
    imagePullPolicy: Never
    command: ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command"]
    args: ["Start-Sleep -Seconds 3600"]
    volumeMounts:
    - name: v1
      mountPath: C:\mnt\ro
      readOnly: true
  volumes:
  - name: v1
    persistentVolumeClaim:
      claimName: pvc-lhstor-1rep
      readOnly: true
EOF
k0s kubectl -n default wait --for=condition=Ready pod/pod-lhstor-ro --timeout=240s
k0s kubectl -n default exec pod-lhstor-ro -- powershell.exe -NoProfile -NonInteractive -Command '
$ErrorActionPreference = "Stop"
if (-not (Test-Path "C:\mnt\ro\a.bin")) { throw "Expected C:\mnt\ro\a.bin to exist on RO mount" }
$blocked = $false
try {
  [IO.File]::WriteAllText("C:\mnt\ro\illegal.txt", "should-fail")
} catch {
  $blocked = $true
}
if (-not $blocked) { throw "Expected write to readOnly LHSTOR volume mount to be rejected!" }
Write-Output "LHSTOR_RO_WORM_OK"
'
cleanup_lhstor
trap - EXIT
`)
	})

	// 1. RED -> GREEN Windows BackingImage Replicas, 4 KiB Partial-Cluster Fallthrough, Cross-OS Rebuild & noschedule/windows Taint
	t.Run("WindowsBackingImageReplicaAndCrossOSRebuild", func(t *testing.T) {
		h := h.forT(t)
		h.run("linux-1", 10*time.Minute, "sh", "-ec", `
cleanup_win_bi() {
  k0s kubectl -n default delete pod/pod-win-bi-ntfs pvc/pvc-win-bi-ntfs --ignore-not-found --wait=true >/dev/null 2>&1 || true
  k0s kubectl delete sc lh-win-bi-ntfs --ignore-not-found >/dev/null 2>&1 || true
  k0s kubectl -n longhorn-system delete volumes.longhorn.io vol-taint-red vol-taint-green vol-win-bi-parity --ignore-not-found --wait=true >/dev/null 2>&1 || true
  k0s kubectl -n longhorn-system delete backingimages.longhorn.io bi-enc-red bi-win-qcow2 bi-win-raw --ignore-not-found --wait=true >/dev/null 2>&1 || true
  k0s kubectl -n longhorn-system delete secret dummy-secret --ignore-not-found >/dev/null 2>&1 || true
  for n in linux-2 linux-3 linux-4 windows-1 windows-2; do
    k0s kubectl -n longhorn-system patch nodes.longhorn.io "$n" --type=merge -p '{"spec":{"tags":[]}}' >/dev/null 2>&1 || true
  done
}
trap cleanup_win_bi EXIT

# --- RED -> GREEN #A: noschedule/windows taint prevents untagged spillover onto Windows C:\ while tolerate/windows schedules ---
for wn in windows-1 windows-2; do
  k0s kubectl -n longhorn-system patch nodes.longhorn.io "$wn" --type=merge -p '{"spec":{"tags":["windows","noschedule/windows"]}}'
done
sleep 3
k0s kubectl -n default exec longhorn-test-runner -- python3 -c "
import requests, time
base = 'http://longhorn-backend.longhorn-system:9500/v1'
# 4-replica untagged volume on 3 Linux + 2 tainted Windows nodes must remain Scheduled=False (RED: refuses to spill onto Windows!)
requests.post(f'{base}/volumes', json={
    'name': 'vol-taint-red',
    'size': str(64 * 1024 * 1024),
    'numberOfReplicas': 4,
    'dataEngine': 'v1',
    'accessMode': 'rwo',
    'frontend': 'blockdev',
}).raise_for_status()
time.sleep(5)
v_red = requests.get(f'{base}/volumes/vol-taint-red').json()
win_reps = [r for r in (v_red.get('replicas') or []) if (r.get('hostId') or '').startswith('windows')]
unsched_reps = [r for r in (v_red.get('replicas') or []) if not r.get('hostId')]
assert not win_reps and len(unsched_reps) == 1, f'untagged volume spilled onto tainted Windows nodes: {v_red}'

# Explicit nodeSelector=['windows','tolerate/windows'] schedules cleanly onto windows-1 & windows-2 (GREEN!)
requests.post(f'{base}/volumes', json={
    'name': 'vol-taint-green',
    'size': str(64 * 1024 * 1024),
    'numberOfReplicas': 2,
    'nodeSelector': ['windows', 'tolerate/windows'],
    'dataEngine': 'v1',
    'accessMode': 'rwo',
    'frontend': 'blockdev',
}).raise_for_status()
for _ in range(30):
    vg = requests.get(f'{base}/volumes/vol-taint-green').json()
    cond_g = {c['type']: c['status'] for c in (vg.get('conditions') or {}).values()} if isinstance(vg.get('conditions'), dict) else {}
    hosts = sorted(r.get('hostId') or '' for r in (vg.get('replicas') or []))
    if cond_g.get('Scheduled') == 'True' and hosts == ['windows-1', 'windows-2']:
        break
    time.sleep(2)
else:
    raise SystemExit(f'tolerated Windows volume failed to schedule: {vg}')
for vname in ('vol-taint-red', 'vol-taint-green'):
    requests.delete(f'{base}/volumes/{vname}').raise_for_status()
for vname in ('vol-taint-red', 'vol-taint-green'):
    for _ in range(30):
        if requests.get(f'{base}/volumes/{vname}').status_code == 404:
            break
        time.sleep(1)
"
for wn in windows-1 windows-2; do
  k0s kubectl -n longhorn-system patch nodes.longhorn.io "$wn" --type=merge -p '{"spec":{"tags":[]}}'
done

# --- GREEN #B: Download & peer-sync BOTH parrot.qcow2 and parrot.raw across Windows HostProcess + Linux BIMs concurrently ---
bi_ip=$(k0s kubectl -n default get svc backing-image-svc -o jsonpath='{.spec.clusterIP}')
k0s kubectl -n longhorn-system patch nodes.longhorn.io windows-1 --type=merge -p '{"spec":{"tags":["winbi-src"]}}'
k0s kubectl -n longhorn-system patch nodes.longhorn.io windows-2 --type=merge -p '{"spec":{"tags":["winbi-peer"]}}'
k0s kubectl -n longhorn-system patch nodes.longhorn.io linux-2 --type=merge -p '{"spec":{"tags":["linbi-peer"]}}'

cat <<EOF | k0s kubectl apply -f -
apiVersion: longhorn.io/v1beta2
kind: BackingImage
metadata:
  name: bi-win-qcow2
  namespace: longhorn-system
spec:
  sourceType: download
  sourceParameters:
    url: "http://${bi_ip}/parrot.qcow2"
  minNumberOfCopies: 1
  nodeSelector:
  - winbi-src
  dataEngine: v1
---
apiVersion: longhorn.io/v1beta2
kind: BackingImage
metadata:
  name: bi-win-raw
  namespace: longhorn-system
spec:
  sourceType: download
  sourceParameters:
    url: "http://${bi_ip}/parrot.raw"
  minNumberOfCopies: 1
  nodeSelector:
  - winbi-src
  dataEngine: v1
EOF

# Wait for BOTH parrot.qcow2 and parrot.raw to be downloaded by Windows HostProcess backing-image-ds-* pods onto windows-1!
for bi in bi-win-qcow2 bi-win-raw; do
  for i in $(seq 1 90); do
    ready=$(k0s kubectl -n longhorn-system get backingimage "$bi" -o json | python3 -c '
import json, sys
st = json.load(sys.stdin).get("status", {}).get("diskFileStatusMap") or {}
vals = [v.get("state") for v in st.values()]
print(len(vals) == 1 and vals[0] == "ready")
')
    [ "$ready" = "True" ] && break
    sleep 2
  done
  [ "$ready" = "True" ] || { k0s kubectl -n longhorn-system get backingimage "$bi" -o yaml >&2; exit 1; }
done

# Verify Windows HostProcess bim-* pods carry required Calico HostProcess safety labels & hostProcess=true
k0s kubectl -n longhorn-system get pods -o json | python3 -c '
import json, sys
win_bims = []
for p in json.load(sys.stdin)["items"]:
    name = p["metadata"]["name"]
    node = p["spec"].get("nodeName", "")
    if (name.startswith("backing-image-") or name.startswith("bim-")) and node.startswith("windows"):
        labels = p["metadata"].get("labels") or {}
        assert labels.get("appmana.io/hostprocess") == "true", f"{name} missing appmana.io/hostprocess: {labels}"
        assert labels.get("appmana-hostprocess") == "true", f"{name} missing appmana-hostprocess: {labels}"
        win_opts = (p["spec"].get("securityContext") or {}).get("windowsOptions") or {}
        assert win_opts.get("hostProcess") is True, f"{name} not hostProcess: {win_opts}"
        win_bims.append((name, node))
assert win_bims, "expected Windows HostProcess BackingImageManager pod on windows-1"
print("Verified Windows HostProcess BIM pods:", win_bims)
'

# --- RED #C: Encrypted clone BackingImage targeting Windows disk is rejected by capability check ---
k0s kubectl -n longhorn-system patch nodes.longhorn.io windows-2 --type=merge -p '{"spec":{"tags":["win-enc-only"]}}'
cat <<'EOF' | k0s kubectl apply -f -
apiVersion: v1
kind: Secret
metadata:
  name: dummy-secret
  namespace: longhorn-system
type: Opaque
stringData:
  CRYPTO_KEY_VALUE: "dummy-passphrase"
  CRYPTO_KEY_PROVIDER: "secret"
---
apiVersion: longhorn.io/v1beta2
kind: BackingImage
metadata:
  name: bi-enc-red
  namespace: longhorn-system
spec:
  sourceType: clone
  sourceParameters:
    backing-image: bi-win-raw
    encryption: encrypt
    secret: dummy-secret
    secret-namespace: longhorn-system
  minNumberOfCopies: 1
  nodeSelector:
  - win-enc-only
  dataEngine: v1
EOF
sleep 6
k0s kubectl -n longhorn-system get backingimage bi-enc-red -o json | python3 -c '
import json, sys
st = json.load(sys.stdin).get("status", {}).get("diskFileStatusMap") or {}
assert len(st) == 0, f"encrypted BackingImage must not schedule onto Windows disk: {st}"
'
k0s kubectl -n longhorn-system delete backingimage bi-enc-red --wait=true
k0s kubectl -n longhorn-system delete secret dummy-secret --ignore-not-found

# Expand bi-win-qcow2 & bi-win-raw across ALL 5 nodes (Windows -> Windows & Windows -> Linux TCP peer sync!)
for n in linux-2 linux-3 linux-4 windows-1 windows-2; do
  k0s kubectl -n longhorn-system patch nodes.longhorn.io "$n" --type=merge -p '{"spec":{"tags":[]}}'
done
for bi in bi-win-qcow2 bi-win-raw; do
  k0s kubectl -n longhorn-system patch backingimage "$bi" --type=merge -p '{"spec":{"nodeSelector":[],"minNumberOfCopies":5}}'
done
for bi in bi-win-qcow2 bi-win-raw; do
  for i in $(seq 1 120); do
    ready=$(k0s kubectl -n longhorn-system get backingimage "$bi" -o json | python3 -c '
import json, sys
d = json.load(sys.stdin).get("status", {})
st = d.get("diskFileStatusMap") or {}
vals = [v.get("state") for v in st.values()]
print(len(vals) == 5 and all(x == "ready" for x in vals) and bool(d.get("checksum")))
')
    [ "$ready" = "True" ] && break
    sleep 2
  done
  [ "$ready" = "True" ] || { k0s kubectl -n longhorn-system get backingimage "$bi" -o yaml >&2; exit 1; }
done

# --- GREEN #D: 4 KiB partial-cluster write fallthrough to parrot.qcow2 + snapshot fast-check checksum + Linux <-> Windows rebuild ---
k0s kubectl -n longhorn-system patch settings.longhorn.io snapshot-data-integrity --type=merge -p '{"value":"{\"v1\":\"enabled\",\"v2\":\"disabled\"}"}'
k0s kubectl -n longhorn-system patch settings.longhorn.io snapshot-data-integrity-immediate-check-after-snapshot-creation --type=merge -p '{"value":"{\"v1\":\"true\",\"v2\":\"false\"}"}'
k0s kubectl -n longhorn-system patch nodes.longhorn.io linux-2 --type=merge -p '{"spec":{"tags":["bi-cross-os"]}}'
k0s kubectl -n longhorn-system patch nodes.longhorn.io windows-1 --type=merge -p '{"spec":{"tags":["bi-cross-os"]}}'

k0s kubectl -n default exec longhorn-pytest-runner -- python3 -c "
import hashlib, os, requests, time
base = 'http://longhorn-backend.longhorn-system:9500/v1'
vol_name = 'vol-win-bi-parity'
# parrot.qcow2 virtual size is 33554432 (32 MiB)
requests.post(f'{base}/volumes', json={
    'name': vol_name,
    'size': str(64 * 1024 * 1024),
    'numberOfReplicas': 2,
    'backingImage': 'bi-win-qcow2',
    'nodeSelector': ['bi-cross-os'],
    'dataEngine': 'v1',
    'accessMode': 'rwo',
    'frontend': 'blockdev',
}).raise_for_status()
for _ in range(60):
    v = requests.get(f'{base}/volumes/{vol_name}').json()
    if v.get('state') == 'detached':
        break
    time.sleep(1)
requests.post(f'{base}/volumes/{vol_name}?action=attach', json={'hostId': 'linux-2', 'disableFrontend': False}).raise_for_status()
for _ in range(90):
    v = requests.get(f'{base}/volumes/{vol_name}').json()
    hosts = sorted(r.get('hostId') or '' for r in (v.get('replicas') or []) if r.get('running'))
    if v.get('state') == 'attached' and v.get('robustness') == 'healthy' and hosts == ['linux-2', 'windows-1']:
        break
    time.sleep(2)
else:
    raise SystemExit(f'mixed BackingImage volume not healthy on linux-2 + windows-1: {v}')

dev = '/dev/longhorn/' + vol_name
for _ in range(30):
    if os.path.exists(dev):
        break
    time.sleep(1)
assert os.path.exists(dev), f'missing block device {dev}'

# Find a 64 KiB cluster in parrot.qcow2 that contains non-zero backing image bytes in sectors 1..15 (4096..65535)
target_off = None
orig_tail = None
with open(dev, 'rb', buffering=0) as f:
    for cluster_idx in range(512):
        off = cluster_idx * 65536
        f.seek(off)
        buf = f.read(65536)
        if any(b != 0 for b in buf[4096:]):
            target_off = off
            orig_tail = buf[4096:]
            break
assert target_off is not None, 'no non-zero 64 KiB cluster tail found in parrot.qcow2'

# Write ONLY 4 KiB at target_off (leaving 4096..65535 untouched in active layer so reads MUST fall through to BackingImage!)
marker = (b'WINBI4K!' * 512)
assert len(marker) == 4096
with open(dev, 'r+b', buffering=0) as f:
    f.seek(target_off)
    f.write(marker)
    os.fsync(f.fileno())

with open(dev, 'rb', buffering=0) as f:
    full_32m_sha = hashlib.sha256(f.read(32 * 1024 * 1024)).hexdigest()

# Create snapshot and verify Linux & Windows replica snapshot checksums match
snap = requests.post(f'{base}/volumes/{vol_name}?action=snapshotCreate', json={'name': 'snap-bi-4k'}).json()
for _ in range(60):
    snaps = requests.post(f'{base}/volumes/{vol_name}?action=snapshotList').json().get('data') or []
    s = next((x for x in snaps if x.get('name') == 'snap-bi-4k'), None)
    if s and s.get('checksum'):
        break
    time.sleep(2)
else:
    raise SystemExit(f'snapshot checksum not computed: {snaps}')

# Delete linux-2 replica so ONLY windows-1 BackingImage replica serves reads, then rebuild linux-2 from windows-1!
v = requests.get(f'{base}/volumes/{vol_name}').json()
lin_rep = next(r['name'] for r in v['replicas'] if r.get('hostId') == 'linux-2')
requests.post(f'{base}/volumes/{vol_name}?action=replicaRemove', json={'name': lin_rep}).raise_for_status()
os.system('echo 3 > /proc/sys/vm/drop_caches')
with open(dev, 'rb', buffering=0) as f:
    f.seek(target_off)
    got_cluster = f.read(65536)
    assert got_cluster[:4096] == marker, '4 KiB write lost on Windows BackingImage replica'
    assert got_cluster[4096:] == orig_tail, 'NTFS 64 KiB sparse zero-fill corrupted untouched BackingImage sectors!'
    f.seek(0)
    win_only_sha = hashlib.sha256(f.read(32 * 1024 * 1024)).hexdigest()
    assert win_only_sha == full_32m_sha, f'Windows-only SHA mismatch: {win_only_sha} != {full_32m_sha}'

# Wait for linux-2 replica to rebuild from windows-1 BackingImage replica
for _ in range(90):
    v = requests.get(f'{base}/volumes/{vol_name}').json()
    if v.get('robustness') == 'healthy' and len([r for r in v['replicas'] if r.get('mode') == 'RW']) == 2:
        break
    time.sleep(2)
else:
    raise SystemExit(f'Linux rebuild from Windows BackingImage replica timed out: {v}')

# Now delete windows-1 replica so windows-1 rebuilds live from linux-2 BackingImage replica!
win_rep = next(r['name'] for r in v['replicas'] if r.get('hostId') == 'windows-1')
requests.post(f'{base}/volumes/{vol_name}?action=replicaRemove', json={'name': win_rep}).raise_for_status()
for _ in range(90):
    v = requests.get(f'{base}/volumes/{vol_name}').json()
    if v.get('robustness') == 'healthy' and len([r for r in v['replicas'] if r.get('mode') == 'RW']) == 2:
        break
    time.sleep(2)
else:
    raise SystemExit(f'Windows rebuild from Linux BackingImage replica timed out: {v}')

os.system('echo 3 > /proc/sys/vm/drop_caches')
with open(dev, 'rb', buffering=0) as f:
    rebuilt_sha = hashlib.sha256(f.read(32 * 1024 * 1024)).hexdigest()
assert rebuilt_sha == full_32m_sha, f'Post-bidirectional-rebuild SHA mismatch: {rebuilt_sha} != {full_32m_sha}'

requests.post(f'{base}/volumes/{vol_name}?action=detach', json={'hostId': ''}).raise_for_status()
for _ in range(60):
    if requests.get(f'{base}/volumes/{vol_name}').json().get('state') == 'detached':
        break
    time.sleep(1)
requests.delete(f'{base}/volumes/{vol_name}').raise_for_status()
print('VERIFIED bidirectional Linux <-> Windows BackingImage 4 KiB parity & rebuild sha256=' + rebuilt_sha)
"

# --- GREEN #E: Windows NTFS PVC backed by bi-win-raw mounted inside a Windows Server Core workload pod ---
for n in linux-2 windows-1; do
  k0s kubectl -n longhorn-system patch nodes.longhorn.io "$n" --type=merge -p '{"spec":{"tags":[]}}'
done
cat <<'EOF' | k0s kubectl apply -f -
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: lh-win-bi-ntfs
provisioner: driver.longhorn.io
allowVolumeExpansion: true
reclaimPolicy: Delete
volumeBindingMode: Immediate
parameters:
  numberOfReplicas: "2"
  backingImage: "bi-win-raw"
  dataEngine: "v1"
  fsType: "ntfs"
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-win-bi-ntfs
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: lh-win-bi-ntfs
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: pod-win-bi-ntfs
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: windows-1
  containers:
  - name: app
    image: mcr.microsoft.com/windows/servercore:ltsc2022
    imagePullPolicy: Never
    command: ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command"]
    args: ["[IO.File]::WriteAllText('C:\\mnt\\bi\\winbi.txt', 'WINDOWS_BACKING_IMAGE_NTFS_OK'); Start-Sleep -Seconds 3600"]
    volumeMounts:
    - name: vol
      mountPath: C:\mnt\bi
  volumes:
  - name: vol
    persistentVolumeClaim:
      claimName: pvc-win-bi-ntfs
EOF
k0s kubectl -n default wait --for=condition=Ready pod/pod-win-bi-ntfs --timeout=240s
for i in $(seq 1 30); do
  winbi_val=$(k0s kubectl -n default exec pod-win-bi-ntfs -- powershell.exe -NoProfile -NonInteractive -Command 'if (Test-Path C:\mnt\bi\winbi.txt) { [Console]::Write((Get-Content -Raw C:\mnt\bi\winbi.txt).Trim()) }' | tr -d '\r')
  [ "$winbi_val" = "WINDOWS_BACKING_IMAGE_NTFS_OK" ] && break
  sleep 1
done
[ "$winbi_val" = "WINDOWS_BACKING_IMAGE_NTFS_OK" ]
k0s kubectl -n default exec pod-win-bi-ntfs -- powershell.exe -NoProfile -NonInteractive -Command "[IO.File]::WriteAllText('C:\mnt\bi\winbi-rw.txt', 'WINBI_RW_OK')"
winbi_rw=$(k0s kubectl -n default exec pod-win-bi-ntfs -- powershell.exe -NoProfile -NonInteractive -Command "Get-Content -Raw 'C:\mnt\bi\winbi-rw.txt'" | tr -d '\r\n')
[ "$winbi_rw" = "WINBI_RW_OK" ]
cleanup_win_bi
trap - EXIT
`)
	})

	// 2. Windows NTFS Snapshot Create, Snapshot Purge, Snapshot Revert, S3 Backup & Restore, and CSI PVC Clone!
	t.Run("WindowsNTFSSnapshotRevertBackupRestoreAndClone", func(t *testing.T) {
		h := h.forT(t)
		h.run("linux-1", 20*time.Minute, "sh", "-ec", `
cleanup_win_ntfs() {
  k0s kubectl -n default delete pod/pod-win-lifecycle pod/pod-win-cloned pod/pod-win-reverted pod/pod-win-restored --ignore-not-found --wait=true >/dev/null 2>&1 || true
  k0s kubectl -n default delete pvc/pvc-win-cloned pvc/pvc-win-lifecycle pvc/pvc-win-restored --ignore-not-found --wait=true >/dev/null 2>&1 || true
  for i in $(seq 1 60); do
    st=$(k0s kubectl -n longhorn-system get volumes.longhorn.io vol-win-restored -o jsonpath='{.status.state}' 2>/dev/null || echo "gone")
    [ "$st" = "detached" ] || [ "$st" = "gone" ] || [ -z "$st" ] && break
    sleep 2
  done
  k0s kubectl delete pv/pv-win-restored --ignore-not-found --wait=true >/dev/null 2>&1 || true
  k0s kubectl -n longhorn-system delete volumes.longhorn.io vol-win-restored --ignore-not-found --wait=true >/dev/null 2>&1 || true
}
trap cleanup_win_ntfs EXIT

# Configure Longhorn default S3 backup target pointing to in-cluster RustFS
k0s kubectl -n longhorn-system patch backuptarget default --type=merge -p '{"spec":{"backupTargetURL":"s3://backupbucket@us-east-1/backupstore","credentialSecret":"rustfs-secret","pollInterval":"5s"}}'
for i in $(seq 1 30); do
  avail=$(k0s kubectl -n longhorn-system get backuptarget default -o jsonpath='{.status.available}')
  [ "$avail" = "true" ] && break
  sleep 2
done
[ "$(k0s kubectl -n longhorn-system get backuptarget default -o jsonpath='{.status.available}')" = "true" ]

cat <<'EOF' | k0s kubectl apply -f -
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: lh-win-ntfs-ha
provisioner: driver.longhorn.io
reclaimPolicy: Delete
volumeBindingMode: Immediate
parameters:
  numberOfReplicas: "2"
  dataEngine: "v1"
  fsType: "ntfs"
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-win-lifecycle
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: lh-win-ntfs-ha
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: pod-win-lifecycle
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: windows-1
  containers:
  - name: writer
    image: mcr.microsoft.com/windows/servercore:ltsc2022
    imagePullPolicy: Never
    command: ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command"]
    args: ["Set-Content -Path 'C:\\mnt\\lh\\state.txt' -Value 'STATE_V1_SNAPSHOT' -NoNewline; Write-Host READY; Start-Sleep -Seconds 3600"]
    volumeMounts:
    - name: data
      mountPath: C:\mnt\lh
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: pvc-win-lifecycle
EOF
k0s kubectl -n default wait --for=condition=Ready pod/pod-win-lifecycle --timeout=240s
k0s kubectl -n default exec pod-win-lifecycle -- powershell.exe -NoProfile -NonInteractive -Command "[IO.File]::WriteAllText('C:\mnt\lh\state.txt', 'STATE_V1_SNAPSHOT')"
# Cleanly cycle the mount once so Windows NTFS commits its MFT/journal for state.txt before online block snapshot & clone
k0s kubectl -n default delete pod/pod-win-lifecycle --wait=true
for i in $(seq 1 60); do
  st=$(k0s kubectl -n longhorn-system get volumes.longhorn.io "$(k0s kubectl -n default get pvc pvc-win-lifecycle -o jsonpath='{.spec.volumeName}')" -o jsonpath='{.status.state}')
  [ "$st" = "detached" ] && break
  sleep 2
done
cat <<'EOF' | k0s kubectl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: pod-win-lifecycle
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: windows-1
  containers:
  - name: writer
    image: mcr.microsoft.com/windows/servercore:ltsc2022
    imagePullPolicy: Never
    command: ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command"]
    args: ["Start-Sleep -Seconds 3600"]
    volumeMounts:
    - name: data
      mountPath: C:\mnt\lh
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: pvc-win-lifecycle
EOF
k0s kubectl -n default wait --for=condition=Ready pod/pod-win-lifecycle --timeout=240s

vol=$(k0s kubectl -n default get pvc pvc-win-lifecycle -o jsonpath='{.spec.volumeName}')

# Take Snapshot S1 via Longhorn Manager API AND create S3 Backup from S1!
bname=$(k0s kubectl -n default exec longhorn-test-runner -- python3 -c "
import requests, time
base = 'http://longhorn-backend.longhorn-system:9500/v1'
r = requests.post(f'{base}/volumes/${vol}?action=snapshotCRCreate', json={'name': 'snap-win-v1'})
r.raise_for_status()
r2 = requests.post(f'{base}/volumes/${vol}?action=snapshotCRCreate', json={'name': 'snap-win-temp'})
r2.raise_for_status()
for sname in ('snap-win-v1', 'snap-win-temp'):
    for _ in range(30):
        sr = requests.post(f'{base}/volumes/${vol}?action=snapshotCRGet', json={'name': sname})
        if sr.status_code == 200 and sr.json().get('readyToUse'):
            break
        time.sleep(0.5)
    else:
        raise SystemExit(f'snapshot CR {sname} did not become readyToUse')
# Overwrite data to V2 and take S3 backup of snap-win-v1
rb = requests.post(f'{base}/volumes/${vol}?action=snapshotBackup', json={'name': 'snap-win-v1'})
rb.raise_for_status()
# Delete snap-win-temp and trigger snapshotPurge
requests.post(f'{base}/volumes/${vol}?action=snapshotCRDelete', json={'name': 'snap-win-temp'}).raise_for_status()
requests.post(f'{base}/volumes/${vol}?action=snapshotPurge').raise_for_status()
for _ in range(90):
    v = requests.get(f'{base}/volumes/${vol}').json()
    bs = v.get('backupStatus') or []
    done = [b for b in bs if b.get('snapshot') == 'snap-win-v1' and b.get('state') == 'Completed']
    if done:
        print(done[0]['backupURL'])
        break
    time.sleep(2)
else:
    raise SystemExit('Windows S3 backup timed out')
")
echo "S3 backup URL: $bname"

# Test CSI PVC-to-PVC Clone of Windows NTFS volume onto windows-2!
cat <<'EOF' | k0s kubectl apply -f -
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-win-cloned
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: lh-win-ntfs-ha
  dataSource:
    kind: PersistentVolumeClaim
    name: pvc-win-lifecycle
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: pod-win-cloned
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: windows-2
  containers:
  - name: reader
    image: mcr.microsoft.com/windows/servercore:ltsc2022
    imagePullPolicy: Never
    command: ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command"]
    args: ["Start-Sleep -Seconds 3600"]
    volumeMounts:
    - name: data
      mountPath: C:\mnt\lh
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: pvc-win-cloned
EOF
k0s kubectl -n default wait --for=condition=Ready pod/pod-win-cloned --timeout=300s
cloned_val=$(k0s kubectl -n default exec pod-win-cloned -- powershell.exe -NoProfile -NonInteractive -Command "Get-Content -Raw 'C:\mnt\lh\state.txt'" | tr -d '\r\n')
[ "$cloned_val" = "STATE_V1_SNAPSHOT" ]
k0s kubectl -n default exec pod-win-cloned -- powershell.exe -NoProfile -NonInteractive -Command "[IO.File]::WriteAllText('C:\mnt\lh\cloned-rw.txt', 'CLONED_RW_OK')"
cloned_rw=$(k0s kubectl -n default exec pod-win-cloned -- powershell.exe -NoProfile -NonInteractive -Command "Get-Content -Raw 'C:\mnt\lh\cloned-rw.txt'" | tr -d '\r\n')
[ "$cloned_rw" = "CLONED_RW_OK" ]

# Overwrite live volume with STATE_V2_MUTATED, detach, revert to snap-win-v1, re-mount on windows-2, and verify STATE_V1_SNAPSHOT!
k0s kubectl -n default exec pod-win-lifecycle -- powershell.exe -NoProfile -NonInteractive -Command "[IO.File]::WriteAllText('C:\mnt\lh\state.txt', 'STATE_V2_MUTATED')"
k0s kubectl -n default delete pod/pod-win-lifecycle --wait=true
for i in $(seq 1 60); do
  st=$(k0s kubectl -n longhorn-system get volumes.longhorn.io "$vol" -o jsonpath='{.status.state}')
  [ "$st" = "detached" ] && break
  sleep 2
done
# Attach headless (disableFrontend=true) for snapshotRevert, revert to snap-win-v1, detach, and mount pod on windows-2!
k0s kubectl -n default exec longhorn-test-runner -- python3 -c "
import requests, time
base = 'http://longhorn-backend.longhorn-system:9500/v1'
requests.post(f'{base}/volumes/${vol}?action=attach', json={'hostId': 'windows-1', 'disableFrontend': True}).raise_for_status()
for _ in range(60):
    v = requests.get(f'{base}/volumes/${vol}').json()
    if v.get('state') == 'attached':
        break
    time.sleep(2)
requests.post(f'{base}/volumes/${vol}?action=snapshotRevert', json={'name': 'snap-win-v1'}).raise_for_status()
requests.post(f'{base}/volumes/${vol}?action=detach', json={'hostId': ''}).raise_for_status()
for _ in range(60):
    v = requests.get(f'{base}/volumes/${vol}').json()
    if v.get('state') == 'detached':
        break
    time.sleep(2)
"
cat <<'EOF' | k0s kubectl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: pod-win-reverted
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: windows-2
  containers:
  - name: reader
    image: mcr.microsoft.com/windows/servercore:ltsc2022
    imagePullPolicy: Never
    command: ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command"]
    args: ["Start-Sleep -Seconds 3600"]
    volumeMounts:
    - name: data
      mountPath: C:\mnt\lh
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: pvc-win-lifecycle
EOF
k0s kubectl -n default wait --for=condition=Ready pod/pod-win-reverted --timeout=240s
rev_val=$(k0s kubectl -n default exec pod-win-reverted -- powershell.exe -NoProfile -NonInteractive -Command "Get-Content -Raw 'C:\mnt\lh\state.txt'" | tr -d '\r\n')
[ "$rev_val" = "STATE_V1_SNAPSHOT" ]
k0s kubectl -n default exec pod-win-reverted -- powershell.exe -NoProfile -NonInteractive -Command "[IO.File]::WriteAllText('C:\mnt\lh\reverted-rw.txt', 'REVERTED_RW_OK')"
rev_rw=$(k0s kubectl -n default exec pod-win-reverted -- powershell.exe -NoProfile -NonInteractive -Command "Get-Content -Raw 'C:\mnt\lh\reverted-rw.txt'" | tr -d '\r\n')
[ "$rev_rw" = "REVERTED_RW_OK" ]

# Restore S3 backup into a brand-new Windows NTFS volume + PV/PVC and mount on windows-1!
k0s kubectl -n default exec longhorn-test-runner -- python3 -c "
import requests, time
base = 'http://longhorn-backend.longhorn-system:9500/v1'
requests.post(f'{base}/volumes', json={
    'name': 'vol-win-restored',
    'fromBackup': '${bname}',
    'numberOfReplicas': 2,
    'dataEngine': 'v1',
    'accessMode': 'rwo',
    'frontend': 'blockdev',
}).raise_for_status()
for _ in range(90):
    v = requests.get(f'{base}/volumes/vol-win-restored').json()
    if v.get('state') == 'detached' and not v.get('restoreRequired'):
        break
    time.sleep(2)
else:
    raise SystemExit('Windows S3 restore timed out')
v = requests.get(f'{base}/volumes/vol-win-restored').json()
requests.post(f'{base}/volumes/vol-win-restored?action=pvCreate', json={'pvName': 'pv-win-restored', 'fsType': 'ntfs'}).raise_for_status()
requests.post(f'{base}/volumes/vol-win-restored?action=pvcCreate', json={'namespace': 'default', 'pvcName': 'pvc-win-restored'}).raise_for_status()
"
cat <<'EOF' | k0s kubectl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: pod-win-restored
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: windows-1
  containers:
  - name: reader
    image: mcr.microsoft.com/windows/servercore:ltsc2022
    imagePullPolicy: Never
    command: ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command"]
    args: ["Start-Sleep -Seconds 3600"]
    volumeMounts:
    - name: data
      mountPath: C:\mnt\lh
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: pvc-win-restored
EOF
k0s kubectl -n default wait --for=condition=Ready pod/pod-win-restored --timeout=240s
restored_val=$(k0s kubectl -n default exec pod-win-restored -- powershell.exe -NoProfile -NonInteractive -Command "Get-Content -Raw 'C:\mnt\lh\state.txt'" | tr -d '\r\n')
[ "$restored_val" = "STATE_V1_SNAPSHOT" ]
k0s kubectl -n default exec pod-win-restored -- powershell.exe -NoProfile -NonInteractive -Command "[IO.File]::WriteAllText('C:\mnt\lh\restored-rw.txt', 'RESTORED_RW_OK')"
restored_rw=$(k0s kubectl -n default exec pod-win-restored -- powershell.exe -NoProfile -NonInteractive -Command "Get-Content -Raw 'C:\mnt\lh\restored-rw.txt'" | tr -d '\r\n')
[ "$restored_rw" = "RESTORED_RW_OK" ]

cleanup_win_ntfs
trap - EXIT
`)
	})

	// 3. Windows kubectl drain failover (windows-1 -> windows-2) + abrupt Windows & Linux VM Crash recovery!
	t.Run("WindowsDrainFailoverAndAbruptVMCrashRecovery", func(t *testing.T) {
		h := h.forT(t)
		h.run("linux-1", 5*time.Minute, "sh", "-ec", `
cat <<'EOF' | k0s kubectl apply -f -
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: lh-win-ntfs-ha
provisioner: driver.longhorn.io
reclaimPolicy: Delete
volumeBindingMode: Immediate
parameters:
  numberOfReplicas: "2"
  dataEngine: "v1"
  fsType: "ntfs"
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-win-failover
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: lh-win-ntfs-ha
  resources:
    requests:
      storage: 1Gi
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: dep-win-failover
  namespace: default
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app: dep-win-failover
  template:
    metadata:
      labels:
        app: dep-win-failover
    spec:
      nodeSelector:
        kubernetes.io/os: windows
      containers:
      - name: app
        image: mcr.microsoft.com/windows/servercore:ltsc2022
        imagePullPolicy: Never
        command: ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command"]
        args: ["if (!(Test-Path 'C:\\mnt\\lh\\ha.txt')) { [IO.File]::WriteAllText('C:\\mnt\\lh\\ha.txt', 'HA_SURVIVED_DRAIN_AND_CRASH') }; Start-Sleep -Seconds 3600"]
        volumeMounts:
        - name: data
          mountPath: C:\mnt\lh
      volumes:
      - name: data
        persistentVolumeClaim:
          claimName: pvc-win-failover
EOF
k0s kubectl -n default rollout status deployment/dep-win-failover --timeout=240s
init_pod=$(k0s kubectl -n default get pods -l app=dep-win-failover -o jsonpath='{.items[0].metadata.name}')
for i in $(seq 1 30); do
  init_val=$(k0s kubectl -n default exec "$init_pod" -- powershell.exe -NoProfile -NonInteractive -Command "if (Test-Path 'C:\mnt\lh\ha.txt') { Get-Content -Raw 'C:\mnt\lh\ha.txt' }" | tr -d '\r\n')
  [ "$init_val" = "HA_SURVIVED_DRAIN_AND_CRASH" ] && break
  sleep 1
done
[ "$init_val" = "HA_SURVIVED_DRAIN_AND_CRASH" ]
orig_node=$(k0s kubectl -n default get pods -l app=dep-win-failover -o jsonpath='{.items[0].spec.nodeName}')
other_node="windows-2"
[ "$orig_node" = "windows-2" ] && other_node="windows-1"

k0s kubectl drain "$orig_node" --ignore-daemonsets --delete-emptydir-data --force --timeout=180s
k0s kubectl -n default rollout status deployment/dep-win-failover --timeout=240s
new_node=$(k0s kubectl -n default get pods -l app=dep-win-failover -o jsonpath='{.items[0].spec.nodeName}')
[ "$new_node" = "$other_node" ]
pod=$(k0s kubectl -n default get pods -l app=dep-win-failover -o jsonpath='{.items[0].metadata.name}')
for i in $(seq 1 30); do
  val=$(k0s kubectl -n default exec "$pod" -- powershell.exe -NoProfile -NonInteractive -Command "if (Test-Path 'C:\mnt\lh\ha.txt') { Get-Content -Raw 'C:\mnt\lh\ha.txt' }" | tr -d '\r\n')
  [ "$val" = "HA_SURVIVED_DRAIN_AND_CRASH" ] && break
  sleep 1
done
[ "$val" = "HA_SURVIVED_DRAIN_AND_CRASH" ]
k0s kubectl -n default exec "$pod" -- powershell.exe -NoProfile -NonInteractive -Command "[IO.File]::WriteAllText('C:\mnt\lh\ha-post-drain.txt', 'POST_DRAIN_RW_OK')"
drain_rw=$(k0s kubectl -n default exec "$pod" -- powershell.exe -NoProfile -NonInteractive -Command "Get-Content -Raw 'C:\mnt\lh\ha-post-drain.txt'" | tr -d '\r\n')
[ "$drain_rw" = "POST_DRAIN_RW_OK" ]
k0s kubectl uncordon "$orig_node"
`)

		// Abrupt KVM Crash of linux-2 AND reboot/recovery while Windows deployment stays Running!
		t.Log("crashing linux-2 via KVM Crash() and verifying recovery")
		if err := h.lab.Node("linux-2").Crash(ctx); err != nil {
			t.Fatalf("linux-2 Crash: %v", err)
		}
		if err := h.lab.Node("linux-2").Start(ctx); err != nil {
			t.Fatalf("linux-2 Start after Crash: %v", err)
		}
		h.ensureSwitchBridge()
		if err := h.resyncStartedNode("linux-2"); err != nil {
			t.Fatalf("linux-2 resync after Crash: %v", err)
		}

		// Abrupt KVM Crash of idle Windows node and recovery to Healthy!
		activeWinNode := strings.TrimSpace(string(h.run("linux-1", 30*time.Second, "k0s", "kubectl", "-n", "default", "get", "pods", "-l", "app=dep-win-failover", "-o", "jsonpath={.items[0].spec.nodeName}")))
		crashWinNode := "windows-1"
		if activeWinNode == "windows-1" {
			crashWinNode = "windows-2"
		}
		t.Logf("crashing %s via KVM Crash() while workload runs on %s, then verifying replica & node recovery", crashWinNode, activeWinNode)
		if err := h.lab.Node(crashWinNode).Crash(ctx); err != nil {
			t.Fatalf("%s Crash: %v", crashWinNode, err)
		}
		if err := h.lab.Node(crashWinNode).Start(ctx); err != nil {
			t.Fatalf("%s Start after Crash: %v", crashWinNode, err)
		}
		h.ensureSwitchBridge()
		if err := h.resyncStartedNode(crashWinNode); err != nil {
			t.Fatalf("%s resync after Crash: %v", crashWinNode, err)
		}
		h.waitAllK8sNodesReady(5 * time.Minute)
		waitLonghornAllNodesAndRunnerReady(t, h)

		h.run("linux-1", 4*time.Minute, "sh", "-ec", `
vol=$(k0s kubectl -n default get pvc pvc-win-failover -o jsonpath='{.spec.volumeName}')
for i in $(seq 1 90); do
  rob=$(k0s kubectl -n longhorn-system get volumes.longhorn.io "$vol" -o jsonpath='{.status.robustness}')
  [ "$rob" = "healthy" ] && break
  sleep 2
done
[ "$(k0s kubectl -n longhorn-system get volumes.longhorn.io "$vol" -o jsonpath='{.status.robustness}')" = "healthy" ]
pod=$(k0s kubectl -n default get pods -l app=dep-win-failover -o jsonpath='{.items[0].metadata.name}')
val=$(k0s kubectl -n default exec "$pod" -- powershell.exe -NoProfile -NonInteractive -Command "Get-Content -Raw 'C:\mnt\lh\ha.txt'" | tr -d '\r\n')
[ "$val" = "HA_SURVIVED_DRAIN_AND_CRASH" ]
k0s kubectl -n default delete deployment/dep-win-failover pvc/pvc-win-failover --wait=true
k0s kubectl delete sc lh-win-ntfs-ha --ignore-not-found
`)
	})
}

// chartTag is the tag the forks' chart deploys repo with.
func chartTag(t *testing.T, media multiNodeMediaMetadata, repo string) string {
	t.Helper()
	tag, ok := media.ChartImages[repo]
	if !ok {
		t.Fatalf("media chart images have no %s: %v", repo, media.ChartImages)
	}
	return tag
}

// TestMixedClusterLiveUpgrade1122To1130 restores the clean base-k0s checkpoint,
// installs production-equivalent Longhorn v1.12.2 + kube-system/csi-proxy:v1.1.2
// with active continuous-I/O Linux RWO, RWX ShareManager, single-replica,
// BackingImage, and extra-disk workloads, performs a live Helm upgrade to
// the forks' Longhorn build + Windows V1 add-on rollout, and verifies zero workload
// disruption, automatic live engine upgrade, and Windows NTFS/ReFS volumes.
func TestMixedClusterLiveUpgrade1122To1130(t *testing.T) {
	if os.Getenv("LABCONTAINERS_RUN_UPGRADE_1122") != "1" {
		t.Skip("set LABCONTAINERS_RUN_UPGRADE_1122=1 to run the live upgrade qualification from v1.12.2 to the forks' build")
	}
	_, _, h, meta := attachSavedMultiNodeSession(t, 90*time.Minute)

	t.Logf("restoring clean base-k0s checkpoint from %s for the live upgrade from v1.12.2", meta.BaseCheckpointDir)
	h.restoreAllVMs(meta.BaseCheckpointDir)
	h.waitAllK8sNodesReady(5 * time.Minute)

	// Free unused k0s bootstrap tars and ensure v1.12.2 images are loaded cleanly without triggering kubelet ImageGC
	for _, ln := range MultiNodeLinuxNames {
		h.waitCmd(ln, 2*time.Minute, "k0s", "ctr", "--namespace=k8s.io", "version")
		runner := ""
		if ln == "linux-1" {
			runner = "k0s ctr --namespace=k8s.io images import --platform=linux/amd64 /mnt/longhorn/linux-e2e-runner.tar >/dev/null\n"
		}
		h.run(ln, 6*time.Minute, "sh", "-ec", `
rm -f /var/lib/k0s/images/*.tar
for img in $(k0s ctr --namespace=k8s.io images ls -q | grep -E ':v1\.13\.[0-9]+|lab-[12]' || true); do
  k0s ctr --namespace=k8s.io images rm "$img" >/dev/null 2>&1 || true
done
k0s ctr --namespace=k8s.io images import --platform=linux/amd64 /mnt/longhorn/linux-longhorn-v1122.tar >/dev/null
k0s ctr --namespace=k8s.io images import --platform=linux/amd64 /mnt/longhorn/linux-workloads.tar >/dev/null
`+runner+pinnedPauseContentCheck)
	}
	for _, wn := range MultiNodeWindowsNames {
		if err := h.importWindowsLonghornMedia(wn, meta.Media.WindowsRegistrarImage); err != nil {
			t.Fatal(err)
		}
	}

	// Copy helm binary from e2e runner image onto linux-1 /usr/local/bin/helm
	h.run("linux-1", 2*time.Minute, "sh", "-ec", helmExtractScript(meta.Media.E2ERunnerImage))

	// 1. Install Longhorn v1.12.2 via Helm with production-equivalent values + kube-system/csi-proxy:v1.1.2 on Windows!
	t.Log("installing Longhorn v1.12.2 + kube-system/csi-proxy:v1.1.2 + active RWO, RWX, BackingImage, and extra-disk workloads")
	h.run("linux-1", 8*time.Minute, "sh", "-ec", fmt.Sprintf(`
export KUBECONFIG=/var/lib/k0s/pki/admin.conf
mkdir -p /opt/upgrade-test

cat <<'EOF' | k0s kubectl apply -f -
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: csi-proxy
  namespace: kube-system
spec:
  selector:
    matchLabels:
      name: csi-proxy
  template:
    metadata:
      labels:
        name: csi-proxy
    spec:
      nodeSelector:
        kubernetes.io/os: windows
      securityContext:
        windowsOptions:
          hostProcess: true
          runAsUserName: "NT AUTHORITY\\SYSTEM"
      hostNetwork: true
      containers:
      - name: csi-proxy
        image: %s
        imagePullPolicy: Never
EOF
k0s kubectl -n kube-system rollout status daemonset/csi-proxy --timeout=180s

cat >/opt/upgrade-test/values-1122.yaml <<'EOF'
networkPolicies:
  restrictInternalTraffic: false
global:
  nodeSelector:
    kubernetes.io/os: linux
  tolerations:
    - key: node-role.kubernetes.io/control-plane
      operator: Exists
      effect: NoSchedule
    - key: node-role.kubernetes.io/master
      operator: Exists
      effect: NoSchedule
image:
  pullPolicy: Never
  csi:
    attacher:
      repository: longhornio/csi-attacher
      tag: v4.13.0-20261028
    provisioner:
      repository: longhornio/csi-provisioner
      tag: v5.3.0-20261028
    nodeDriverRegistrar:
      repository: longhornio/csi-node-driver-registrar
      tag: v2.18.0-20261028
    resizer:
      repository: longhornio/csi-resizer
      tag: v2.3.0-20261028
    snapshotter:
      repository: longhornio/csi-snapshotter
      tag: v8.7.0-20261028
    livenessProbe:
      repository: longhornio/livenessprobe
      tag: v2.20.0-20261028
longhornUI:
  replicas: 1
preUpgradeChecker:
  jobEnabled: false
  upgradeVersionCheck: false
defaultSettings:
  logLevel: Info
  concurrentAutomaticEngineUpgradePerNodeLimit: 1
  nodeDrainPolicy: block-for-eviction-if-contains-last-replica
  taintToleration: "node-role.kubernetes.io/control-plane:NoSchedule;node-role.kubernetes.io/master:NoSchedule"
  systemManagedComponentsNodeSelector: "kubernetes.io/os:linux"
  orphanResourceAutoDeletion: "replica-data;instance"
  backingImageCleanupWaitInterval: 1440
  storageMinimalAvailablePercentage: 10
EOF

helm upgrade --install longhorn /mnt/longhorn/charts/longhorn-1.12.2.tgz \
  --namespace longhorn-system --create-namespace \
  -f /opt/upgrade-test/values-1122.yaml --wait --timeout 10m

k0s kubectl -n longhorn-system rollout status daemonset/longhorn-manager --timeout=180s
k0s kubectl -n longhorn-system rollout status deployment/longhorn-driver-deployer --timeout=180s
for i in $(seq 1 60); do k0s kubectl -n longhorn-system get daemonset/longhorn-csi-plugin >/dev/null 2>&1 && break; sleep 2; done
k0s kubectl -n longhorn-system rollout status daemonset/longhorn-csi-plugin --timeout=180s
`, meta.Media.CSIProxyV112Image))

	// Configure extra disk + disabled root disk on linux-2, StorageClasses (longhorn-rwx, longhorn-single-replica), BackingImage, and continuous writers!
	h.run("linux-1", 8*time.Minute, "sh", "-ec", fmt.Sprintf(`
# Wait for all 3 Linux Longhorn nodes Ready
for i in $(seq 1 60); do
  cnt=$(k0s kubectl -n longhorn-system get nodes.longhorn.io -o json | python3 -c '
import json, sys
items = json.load(sys.stdin)["items"]
ready = [n for n in items if any(c["type"]=="Ready" and c["status"]=="True" for c in (n.get("status",{}).get("conditions") or []))]
print(len(ready))
')
  [ "$cnt" -ge 3 ] && break
  sleep 2
done

# Mirror extra-disks.yaml pattern on linux-2: disable root /var/lib/longhorn scheduling and add /var/lib/longhorn-extra
k0s kubectl -n longhorn-system get nodes.longhorn.io linux-2 -o json | python3 -c '
import json, subprocess, sys
n = json.load(sys.stdin)
for k, d in n["spec"]["disks"].items():
    d["allowScheduling"] = False
n["spec"]["disks"]["extra-nvme"] = {
    "allowScheduling": True,
    "diskType": "filesystem",
    "evictionRequested": False,
    "path": "/var/lib/longhorn-extra",
    "storageReserved": 0,
    "tags": []
}
p = subprocess.run(["k0s", "kubectl", "replace", "-f", "-"], input=json.dumps(n).encode(), check=True)
'

# Serve parrot.qcow2 & create BackingImage + StorageClasses + continuous I/O RWO, RWX, and BackingImage workloads!
cat <<EOF | k0s kubectl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: bi-upgrade-httpd
  namespace: default
  labels:
    app: bi-upgrade-httpd
spec:
  nodeSelector:
    kubernetes.io/hostname: linux-1
  tolerations:
  - key: node-role.kubernetes.io/control-plane
    operator: Exists
    effect: NoSchedule
  containers:
  - name: httpd
    image: %s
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
  name: bi-upgrade-svc
  namespace: default
spec:
  selector:
    app: bi-upgrade-httpd
  ports:
  - port: 80
    targetPort: 8080
EOF
k0s kubectl -n default wait --for=condition=Ready pod/bi-upgrade-httpd --timeout=120s
bi_ip=$(k0s kubectl -n default get svc bi-upgrade-svc -o jsonpath='{.spec.clusterIP}')

cat <<EOF | k0s kubectl apply -f -
apiVersion: longhorn.io/v1beta2
kind: BackingImage
metadata:
  name: bi-dataset-v1122
  namespace: longhorn-system
spec:
  sourceType: download
  sourceParameters:
    url: "http://${bi_ip}/parrot.qcow2"
  minNumberOfCopies: 2
  dataEngine: v1
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: longhorn-rwx
allowVolumeExpansion: true
parameters:
  dataLocality: best-effort
  fsType: ext4
  migratable: "false"
  numberOfReplicas: "2"
  staleReplicaTimeout: "30"
provisioner: driver.longhorn.io
reclaimPolicy: Delete
volumeBindingMode: Immediate
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: longhorn-single-replica
allowVolumeExpansion: true
parameters:
  dataLocality: best-effort
  fsType: ext4
  migratable: "false"
  numberOfReplicas: "1"
  staleReplicaTimeout: "30"
provisioner: driver.longhorn.io
reclaimPolicy: Delete
volumeBindingMode: Immediate
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: longhorn-bi-dataset
allowVolumeExpansion: true
parameters:
  backingImage: bi-dataset-v1122
  fsType: ext4
  numberOfReplicas: "2"
provisioner: driver.longhorn.io
reclaimPolicy: Delete
volumeBindingMode: Immediate
EOF

for i in $(seq 1 90); do
  ok=$(k0s kubectl -n longhorn-system get backingimage bi-dataset-v1122 -o json | python3 -c '
import json, sys
st = json.load(sys.stdin).get("status", {}).get("diskFileStatusMap") or {}
print(len(st) >= 2 and all(v.get("state") == "ready" for v in st.values()))
')
  [ "$ok" = "True" ] && break
  sleep 2
done

cat <<'EOF' | k0s kubectl apply -f -
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-upg-rwo
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: longhorn
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-upg-rwx
  namespace: default
spec:
  accessModes: [ReadWriteMany]
  storageClassName: longhorn-rwx
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-upg-single
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: longhorn-single-replica
  resources:
    requests:
      storage: 512Mi
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-upg-bi
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: longhorn-bi-dataset
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: writer-upg-rwo
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: linux-4
  containers:
  - name: writer
    image: docker.io/library/alpine:3.20
    imagePullPolicy: Never
    command: ["sh", "-c", "echo PRE_UPGRADE_RWO >/mnt/data/seed.txt; sync; i=0; while [ ! -f /tmp/stop ]; do i=$((i+1)); echo $i >/mnt/data/seq.txt || echo ERR >>/mnt/data/errors.txt; sync; sleep 0.2; done; sleep 3600"]
    volumeMounts:
    - name: vol
      mountPath: /mnt/data
  volumes:
  - name: vol
    persistentVolumeClaim:
      claimName: pvc-upg-rwo
---
apiVersion: v1
kind: Pod
metadata:
  name: writer-upg-rwx-1
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: linux-2
  containers:
  - name: writer
    image: docker.io/library/alpine:3.20
    imagePullPolicy: Never
    command: ["sh", "-c", "echo PRE_UPGRADE_RWX >/mnt/rwx/seed.txt; sync; i=0; while [ ! -f /tmp/stop ]; do i=$((i+1)); echo $i >/mnt/rwx/seq1.txt || echo ERR >>/mnt/rwx/errors.txt; sleep 0.3; done; sleep 3600"]
    volumeMounts:
    - name: vol
      mountPath: /mnt/rwx
  volumes:
  - name: vol
    persistentVolumeClaim:
      claimName: pvc-upg-rwx
---
apiVersion: v1
kind: Pod
metadata:
  name: writer-upg-rwx-2
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: linux-3
  containers:
  - name: reader
    image: docker.io/library/alpine:3.20
    imagePullPolicy: Never
    command: ["sh", "-c", "while [ ! -f /mnt/rwx/seed.txt ] && [ ! -f /tmp/stop ]; do sleep 0.2; done; while [ ! -f /tmp/stop ]; do cat /mnt/rwx/seed.txt >/dev/null || echo ERR >>/mnt/rwx/errors2.txt; sleep 0.3; done; sleep 3600"]
    volumeMounts:
    - name: vol
      mountPath: /mnt/rwx
  volumes:
  - name: vol
    persistentVolumeClaim:
      claimName: pvc-upg-rwx
---
apiVersion: v1
kind: Pod
metadata:
  name: writer-upg-bi
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: linux-3
  containers:
  - name: app
    image: docker.io/library/alpine:3.20
    imagePullPolicy: Never
    command: ["sh", "-c", "echo PRE_UPGRADE_BI >/mnt/bi/seed.txt; sync; sleep 3600"]
    volumeMounts:
    - name: vol
      mountPath: /mnt/bi
  volumes:
  - name: vol
    persistentVolumeClaim:
      claimName: pvc-upg-bi
EOF
k0s kubectl -n default wait --for=condition=Ready pod/writer-upg-rwo pod/writer-upg-rwx-1 pod/writer-upg-rwx-2 pod/writer-upg-bi --timeout=300s
k0s kubectl -n default exec writer-upg-rwx-2 -- sh -ec 'for i in $(seq 1 50); do [ -f /mnt/rwx/seed.txt ] && exit 0; sleep 0.2; done; exit 1'
`, meta.Media.E2ERunnerImage))

	// 2. Perform live Helm upgrade from v1.12.2 to the forks' build + kube-system/csi-proxy upgrade + Windows V1 add-on rollout!
	t.Log("performing live Helm upgrade from Longhorn v1.12.2 to " + meta.Media.LonghornVersion + " + Windows V1 add-on rollout while RWO/RWX/BackingImage writers remain active")
	for _, ln := range MultiNodeLinuxNames {
		h.run(ln, 6*time.Minute, "sh", "-ec", `
k0s ctr --namespace=k8s.io images import --platform=linux/amd64 /mnt/longhorn/linux-longhorn.tar >/dev/null
`)
	}
	for _, wn := range MultiNodeWindowsNames {
		if err := h.importWindowsLonghornMedia(wn, meta.Media.WindowsRegistrarImage); err != nil {
			t.Fatal(err)
		}
	}
	winAddonRendered := renderWindowsV1Manifest(loadLocalOrISOWindowsV1Manifest(h), meta.Media, DataSubnet+","+PodCIDR+","+ServiceCIDR)
	if err := h.lab.Node("linux-1").Put(h.ctx, "/opt/upgrade-test/longhorn-windows-v1.yaml", 0644, winAddonRendered); err != nil {
		t.Fatalf("upload rendered longhorn-windows-v1.yaml: %v", err)
	}
	mgrReg, mgrRepo, mgrTag := splitHelmImageRef(t, meta.Media.ManagerImage)
	engReg, engRepo, engTag := splitHelmImageRef(t, meta.Media.EngineImageA)
	imReg, imRepo, imTag := splitHelmImageRef(t, meta.Media.InstanceManagerImage)
	bimReg, bimRepo, bimTag := splitHelmImageRef(t, meta.Media.BackingImageManagerImage)

	h.run("linux-1", 10*time.Minute, "sh", "-ec", fmt.Sprintf(`
export KUBECONFIG=/var/lib/k0s/pki/admin.conf

# Upgrade kube-system/csi-proxy to our drop-in containerd 2.x compatible image (or remove kube-system duplicate when longhorn-windows-v1 manages csi-proxy)
k0s kubectl -n kube-system set image daemonset/csi-proxy csi-proxy=%[1]s
k0s kubectl -n kube-system rollout status daemonset/csi-proxy --timeout=180s
# Remove kube-system/csi-proxy before applying longhorn-windows-v1.yaml (which owns longhorn-system/csi-proxy on the same host named pipes)
k0s kubectl -n kube-system delete daemonset csi-proxy --wait=true

cat >/opt/upgrade-test/values-1130.yaml <<EOF
networkPolicies:
  restrictInternalTraffic: false
global:
  nodeSelector:
    kubernetes.io/os: linux
  tolerations:
    - key: node-role.kubernetes.io/control-plane
      operator: Exists
      effect: NoSchedule
    - key: node-role.kubernetes.io/master
      operator: Exists
      effect: NoSchedule
image:
  pullPolicy: Never
  longhorn:
    manager:
      registry: %[2]s
      repository: %[3]s
      tag: %[4]s
    engine:
      registry: %[5]s
      repository: %[6]s
      tag: %[7]s
    instanceManager:
      registry: %[8]s
      repository: %[9]s
      tag: %[10]s
    ui:
      repository: longhornio/longhorn-ui
      tag: %[11]s
    shareManager:
      repository: longhornio/longhorn-share-manager
      tag: %[12]s
    backingImageManager:
      registry: %[13]s
      repository: %[14]s
      tag: %[15]s
    supportBundleKit:
      repository: longhornio/support-bundle-kit
      tag: %[16]s
  csi:
    attacher:
      repository: longhornio/csi-attacher
      tag: %[17]s
    provisioner:
      repository: longhornio/csi-provisioner
      tag: %[18]s
    nodeDriverRegistrar:
      repository: longhornio/csi-node-driver-registrar
      tag: %[19]s
    resizer:
      repository: longhornio/csi-resizer
      tag: %[20]s
    snapshotter:
      repository: longhornio/csi-snapshotter
      tag: %[21]s
    livenessProbe:
      repository: longhornio/livenessprobe
      tag: %[22]s
longhornUI:
  replicas: 1
preUpgradeChecker:
  jobEnabled: false
  upgradeVersionCheck: false
defaultSettings:
  logLevel: Info
  concurrentAutomaticEngineUpgradePerNodeLimit: 1
  nodeDrainPolicy: block-for-eviction-if-contains-last-replica
  taintToleration: "node-role.kubernetes.io/control-plane:NoSchedule;node-role.kubernetes.io/master:NoSchedule"
  systemManagedComponentsNodeSelector: "kubernetes.io/os:linux"
  orphanResourceAutoDeletion: "replica-data;instance"
  backingImageCleanupWaitInterval: 1440
  storageMinimalAvailablePercentage: 10
EOF

helm upgrade longhorn /mnt/longhorn/charts/longhorn-%[23]s \
  --namespace longhorn-system \
  -f /opt/upgrade-test/values-1130.yaml --wait --timeout 10m

k0s kubectl -n longhorn-system delete networkpolicy --all --ignore-not-found
k0s kubectl apply -f /opt/upgrade-test/longhorn-windows-v1.yaml

k0s kubectl -n longhorn-system rollout status daemonset/longhorn-manager --timeout=180s
k0s kubectl -n longhorn-system rollout status deployment/longhorn-global-manager --timeout=180s
k0s kubectl -n longhorn-system rollout status daemonset/longhorn-manager-windows --timeout=180s
k0s kubectl -n longhorn-system rollout status deployment/longhorn-driver-deployer --timeout=180s
for i in $(seq 1 60); do k0s kubectl -n longhorn-system get daemonset/longhorn-csi-plugin >/dev/null 2>&1 && break; sleep 2; done
k0s kubectl -n longhorn-system rollout status daemonset/longhorn-csi-plugin --timeout=180s
k0s kubectl -n longhorn-system rollout status daemonset/longhorn-csi-proxy-windows --timeout=180s
k0s kubectl -n longhorn-system rollout status daemonset/longhorn-csi-plugin-windows --timeout=180s
`, meta.Media.CSIProxyGreenImage,
		mgrReg, mgrRepo, mgrTag,
		engReg, engRepo, engTag,
		imReg, imRepo, imTag,
		chartTag(t, meta.Media, "longhornio/longhorn-ui"), chartTag(t, meta.Media, "longhornio/longhorn-share-manager"),
		bimReg, bimRepo, bimTag,
		chartTag(t, meta.Media, "longhornio/support-bundle-kit"),
		chartTag(t, meta.Media, "longhornio/csi-attacher"), chartTag(t, meta.Media, "longhornio/csi-provisioner"),
		chartTag(t, meta.Media, "longhornio/csi-node-driver-registrar"), chartTag(t, meta.Media, "longhornio/csi-resizer"),
		chartTag(t, meta.Media, "longhornio/csi-snapshotter"), chartTag(t, meta.Media, "longhornio/livenessprobe"),
		strings.TrimPrefix(meta.Media.LonghornVersion, "v")))

	// 3. Verify zero I/O errors, zero workload restarts, automatic live engine upgrade to the forks' engine, AND Windows NTFS + ReFS RWO post-upgrade!
	t.Log("verifying zero continuous-I/O errors, automatic live engine upgrade to " + meta.Media.LonghornVersion + ", and Windows NTFS/ReFS volumes post-upgrade")
	h.run("linux-1", 8*time.Minute, "sh", "-ec", fmt.Sprintf(`
for p in writer-upg-rwo writer-upg-rwx-1 writer-upg-rwx-2 writer-upg-bi; do
  restarts=$(k0s kubectl -n default get pod "$p" -o jsonpath='{.status.containerStatuses[0].restartCount}')
  [ "$restarts" = "0" ]
done
k0s kubectl -n default exec writer-upg-rwo -- sh -ec 'touch /tmp/stop && test ! -f /mnt/data/errors.txt && [ "$(cat /mnt/data/seed.txt)" = "PRE_UPGRADE_RWO" ]'
k0s kubectl -n default exec writer-upg-rwx-1 -- sh -ec 'touch /tmp/stop && test ! -f /mnt/rwx/errors.txt && [ "$(cat /mnt/rwx/seed.txt)" = "PRE_UPGRADE_RWX" ]'
k0s kubectl -n default exec writer-upg-rwx-2 -- sh -ec 'touch /tmp/stop && test ! -f /mnt/rwx/errors2.txt && [ "$(cat /mnt/rwx/seed.txt)" = "PRE_UPGRADE_RWX" ]'
k0s kubectl -n default exec writer-upg-bi -- sh -ec '[ "$(cat /mnt/bi/seed.txt)" = "PRE_UPGRADE_BI" ]'

# Verify concurrentAutomaticEngineUpgradePerNodeLimit=1 automatically live-upgrades attached engines to the forks' engine image!
for pvc in pvc-upg-rwo pvc-upg-rwx pvc-upg-bi; do
  vol=$(k0s kubectl -n default get pvc "$pvc" -o jsonpath='{.spec.volumeName}')
  for i in $(seq 1 120); do
    cur=$(k0s kubectl -n longhorn-system get volumes.longhorn.io "$vol" -o jsonpath='{.status.currentImage}')
    [ "$cur" = "%s" ] && break
    sleep 2
  done
  [ "$(k0s kubectl -n longhorn-system get volumes.longhorn.io "$vol" -o jsonpath='{.status.currentImage}')" = "%s" ]
done

# Provision post-upgrade Windows NTFS and ReFS volumes on windows-1 & windows-2 using longhorn-windows-v1.yaml StorageClasses!
cat <<'EOF' | k0s kubectl apply -f -
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-postupg-ntfs
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: longhorn-windows-ntfs
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pvc-postupg-refs
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: longhorn-windows-refs
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: pod-postupg-ntfs
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: windows-1
  containers:
  - name: app
    image: mcr.microsoft.com/windows/servercore:ltsc2022
    imagePullPolicy: Never
    command: ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command"]
    args: ["[IO.File]::WriteAllText('C:\\mnt\\lh\\ok.txt', 'POST_UPGRADE_NTFS_OK'); Start-Sleep -Seconds 3600"]
    volumeMounts:
    - name: data
      mountPath: C:\mnt\lh
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: pvc-postupg-ntfs
---
apiVersion: v1
kind: Pod
metadata:
  name: pod-postupg-refs
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: windows-2
  containers:
  - name: app
    image: mcr.microsoft.com/windows/servercore:ltsc2022
    imagePullPolicy: Never
    command: ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command"]
    args: ["[IO.File]::WriteAllText('C:\\mnt\\lh\\ok.txt', 'POST_UPGRADE_REFS_OK'); Start-Sleep -Seconds 3600"]
    volumeMounts:
    - name: data
      mountPath: C:\mnt\lh
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: pvc-postupg-refs
EOF
k0s kubectl -n default wait --for=condition=Ready pod/pod-postupg-ntfs pod/pod-postupg-refs --timeout=300s
for i in $(seq 1 30); do
  ntfs_ok=$(k0s kubectl -n default exec pod-postupg-ntfs -- powershell.exe -NoProfile -NonInteractive -Command 'if (Test-Path C:\mnt\lh\ok.txt) { Get-Content -Raw C:\mnt\lh\ok.txt }' | tr -d '\r\n')
  refs_ok=$(k0s kubectl -n default exec pod-postupg-refs -- powershell.exe -NoProfile -NonInteractive -Command 'if (Test-Path C:\mnt\lh\ok.txt) { Get-Content -Raw C:\mnt\lh\ok.txt }' | tr -d '\r\n')
  [ "$ntfs_ok" = "POST_UPGRADE_NTFS_OK" ] && [ "$refs_ok" = "POST_UPGRADE_REFS_OK" ] && break
  sleep 1
done
[ "$ntfs_ok" = "POST_UPGRADE_NTFS_OK" ]
[ "$refs_ok" = "POST_UPGRADE_REFS_OK" ]
`, meta.Media.EngineImageA, meta.Media.EngineImageA))
}

func TestCleanupMultiNodeMixedCluster(t *testing.T) {
	if os.Getenv("LABCONTAINERS_CLEANUP_MULTINODE") != "1" {
		t.Skip("set LABCONTAINERS_CLEANUP_MULTINODE=1 to destroy the kept multi-node session")
	}
	ctx, _, h, meta := attachSavedMultiNodeSession(t, 10*time.Minute)
	if err := h.lab.Destroy(ctx); err != nil {
		t.Fatalf("destroy session %s: %v", meta.SessionID, err)
	}
	_ = os.Remove(multiNodeSessionFile(meta.StateDir))
	t.Logf("cleanly destroyed multi-node session %s", meta.SessionID)
}

// TestExecOnKeptNode runs one command on a node of the kept session, for
// inspecting a lab after a failed stage: make exec NODE=windows-1 CMD='...'.
// Windows commands run under PowerShell. LABCONTAINERS_EXEC_TIMEOUT (a Go
// duration, default 5m) bounds the command. LABCONTAINERS_EXEC_PUT
// (LOCAL=GUEST) copies a file onto the node first.
func TestExecOnKeptNode(t *testing.T) {
	node := os.Getenv("LABCONTAINERS_EXEC_NODE")
	if node == "" {
		t.Skip("set LABCONTAINERS_EXEC_NODE and LABCONTAINERS_EXEC_CMD")
	}
	cmd := os.Getenv("LABCONTAINERS_EXEC_CMD")
	argv := []string{"sh", "-c", cmd}
	if strings.HasPrefix(node, "windows") {
		argv = []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", cmd}
	}
	timeout := 5 * time.Minute
	if v := os.Getenv("LABCONTAINERS_EXEC_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatalf("LABCONTAINERS_EXEC_TIMEOUT: %v", err)
		}
		timeout = d
	}
	ctx, _, h, _ := attachSavedMultiNodeSession(t, timeout+5*time.Minute)
	// LABCONTAINERS_EXEC_PUT is LOCAL=GUEST: a file copied onto the node first.
	if put := os.Getenv("LABCONTAINERS_EXEC_PUT"); put != "" {
		local, guest, ok := strings.Cut(put, "=")
		if !ok {
			t.Fatalf("LABCONTAINERS_EXEC_PUT %q is not LOCAL=GUEST", put)
		}
		data, err := os.ReadFile(local)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.lab.Node(node).Put(ctx, guest, 0755, data); err != nil {
			t.Fatal(err)
		}
	}
	r := h.execRaw(node, timeout, argv...)
	fmt.Printf("%s", r.GetStdout())
	fmt.Fprintf(os.Stderr, "%s", r.GetStderr())
	if r.GetExitCode() != 0 {
		t.Fatalf("exit %d", r.GetExitCode())
	}
}

// TestPutOnKeptNode copies a local file onto a node of the kept session:
// LABCONTAINERS_PUT_NODE, LABCONTAINERS_PUT_SRC (local path) and
// LABCONTAINERS_PUT_DST (path on the node).
func TestPutOnKeptNode(t *testing.T) {
	node := os.Getenv("LABCONTAINERS_PUT_NODE")
	if node == "" {
		t.Skip("set LABCONTAINERS_PUT_NODE, LABCONTAINERS_PUT_SRC and LABCONTAINERS_PUT_DST")
	}
	data, err := os.ReadFile(os.Getenv("LABCONTAINERS_PUT_SRC"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, _, h, _ := attachSavedMultiNodeSession(t, 10*time.Minute)
	if err := h.lab.Node(node).Put(ctx, os.Getenv("LABCONTAINERS_PUT_DST"), 0755, data); err != nil {
		t.Fatal(err)
	}
}

// splitHelmImageRef parses an image reference into (registry, repository, tag)
// for Longhorn v1.13+ Helm values, where an empty registry defaults to docker.io.
func splitHelmImageRef(t *testing.T, image string) (string, string, string) {
	t.Helper()
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		t.Fatalf("parse image reference %q: %v", image, err)
	}
	tagged, ok := named.(reference.Tagged)
	if !ok {
		t.Fatalf("image reference %q has no tag", image)
	}
	return reference.Domain(named), reference.Path(named), tagged.Tag()
}

// helmExtractScript copies helm out of the e2e runner image. ctr looks images
// up by the exact stored name, which is the normalized docker.io form.
func helmExtractScript(image string) string {
	named, err := reference.ParseNormalizedNamed(image)
	if err == nil {
		image = named.String()
	}
	return fmt.Sprintf(`
k0s ctr --address /run/k0s/containerd.sock --namespace=k8s.io run --rm %s extract-helm cat /usr/local/bin/helm >/usr/local/bin/helm
chmod 0755 /usr/local/bin/helm
k0s kubectl config view --raw >/root/.kube-config
`, image)
}
