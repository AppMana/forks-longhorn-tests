package labcontainers

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	labv1 "github.com/appmana/labcontainers/api/v1"
)

func (h *labExecHelper) execPSWithSpawnRetry(nodeName string, timeout time.Duration, script string) *labv1.ExecResponse {
	h.t.Helper()
	args := h.psArgs(script)
	for attempt := 0; ; attempt++ {
		r := h.execRaw(nodeName, timeout, args...)
		if r.GetExitCode() != 128 || len(r.GetStdout()) != 0 || len(r.GetStderr()) != 0 || attempt >= 2 {
			return r
		}
		h.t.Logf("retrying transient Windows CreateProcess exit 128 on %s (attempt %d)", nodeName, attempt+1)
		time.Sleep(2 * time.Second)
	}
}

// windowsGoToolchainBinaries are the Windows binaries package_media.py
// records in go-toolchain.txt: the native unit tests and the engine and
// instance-manager executables the lab runs.
var windowsGoToolchainBinaries = []string{
	"sparse_windows.test.exe",
	"replica_windows.test.exe",
	"qcow_windows.test.exe",
	"bim_util_windows.test.exe",
	"backupstore_windows.test.exe",
	"manager_controller_windows.test.exe",
	"manager_monitor_windows.test.exe",
	"manager_windowscsi_windows.test.exe",
	"im_target_windows.test.exe",
	"csiproxy_disk_windows.test.exe",
	"commonlibs_ns_windows.test.exe",
	"commonlibs_sys_windows.test.exe",
	"longhorn-a.exe",
	"longhorn-b.exe",
	"longhorn-instance-manager.exe",
	"backing-image-manager.exe",
}

// windowsPOSIXRemoveAllMinor is the first Go 1.x release whose os.RemoveAll
// deletes with POSIX semantics on Windows. The replica removes and reuses
// names of images it still holds open; sparse-tools grants FILE_SHARE_DELETE
// for that, and older toolchains' RemoveAll leaves the name in place.
const windowsPOSIXRemoveAllMinor = 25

// checkWindowsGoToolchain validates go-toolchain.txt and returns the release
// every recorded binary was built with.
func checkWindowsGoToolchain(content string) (string, error) {
	recorded := map[string]string{}
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r", ""), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return "", fmt.Errorf("go-toolchain.txt line %q is not \"<binary> <go release>\"", line)
		}
		recorded[fields[0]] = fields[1]
	}
	version := ""
	for _, name := range windowsGoToolchainBinaries {
		got, ok := recorded[name]
		if !ok {
			return "", fmt.Errorf("go-toolchain.txt does not record %s", name)
		}
		if version == "" {
			version = got
		} else if got != version {
			return "", fmt.Errorf("%s was built with %s but %s with %s", name, got, windowsGoToolchainBinaries[0], version)
		}
	}
	m := goReleaseVersion.FindStringSubmatch(version)
	if m == nil {
		return "", fmt.Errorf("%q is not a Go 1.x release version", version)
	}
	minor, err := strconv.Atoi(m[1])
	if err != nil {
		return "", err
	}
	if minor < windowsPOSIXRemoveAllMinor {
		return "", fmt.Errorf("binaries were built with %s; os.RemoveAll deletes with POSIX semantics on Windows only from go1.%d", version, windowsPOSIXRemoveAllMinor)
	}
	return version, nil
}

var goReleaseVersion = regexp.MustCompile(`^go1\.(\d+)(?:\.\d+|rc\d+)?$`)

// windowsNativeUnitTests are Go test binaries cross-compiled onto the media
// ISO. They exercise file semantics that only Windows enforces, such as
// removing, hard linking and renaming files that are still open.
var windowsNativeUnitTests = []struct {
	Name   string
	Binary string
	Args   []string
}{
	{"SparseTools", "sparse_windows.test.exe", []string{"-test.v"}},
	{"EngineReplica", "replica_windows.test.exe", []string{"-test.v", "-check.v"}},
	{"EngineQcow", "qcow_windows.test.exe", []string{"-test.v"}},
	{"BackingImageUtil", "bim_util_windows.test.exe", []string{"-test.v"}},
	{"Backupstore", "backupstore_windows.test.exe", []string{"-test.v"}},
	{"ManagerController", "manager_controller_windows.test.exe", []string{"-test.v", "-check.v"}},
	{"ManagerMonitor", "manager_monitor_windows.test.exe", []string{"-test.v"}},
	{"ManagerWindowsCSI", "manager_windowscsi_windows.test.exe", []string{"-test.v"}},
	{"InstanceManagerTarget", "im_target_windows.test.exe", []string{"-test.v"}},
	{"CSIProxyDisk", "csiproxy_disk_windows.test.exe", []string{"-test.v"}},
	{"CommonLibsNs", "commonlibs_ns_windows.test.exe", []string{"-test.v", "-check.v"}},
	{"CommonLibsSys", "commonlibs_sys_windows.test.exe", []string{"-test.v", "-check.v"}},
}

// windowsNativeUnitVolumes are the system NTFS volume, which allocates
// sparse files in 64 KiB units, and ReFS VHDX volumes with 4 KiB and 64 KiB
// clusters. Every suite runs in full on each.
var windowsNativeUnitVolumes = []struct {
	Name string
	Dir  string
	// Cluster is the ReFS cluster size of the VHDX volume; 0 is C:.
	Cluster int
}{
	{"NTFS", `C:\LabQualification\unit-tmp`, 0},
	{"ReFS4K", `C:\LabQualification\refs4k\unit-tmp`, 4096},
	{"ReFS64K", `C:\LabQualification\refs64k\unit-tmp`, 65536},
}

// windowsNativeUnitRedBaselines are pre-fix builds placed under extra\ on the
// media. Each must fail, and fail in the named tests, on every volume it names
// (all of them when it names none).
var windowsNativeUnitRedBaselines = []struct {
	Src      string
	Binary   string
	Args     []string
	MustFail []string
	Volumes  []string
}{
	{`extra\sparse_windows_base.test.exe`, "sparse_windows_base.test.exe", []string{"-test.v"}, []string{"--- FAIL: TestDirectFileAllowsNameChangesWhileOpen"}, nil},
	{`extra\replica_windows_base.test.exe`, "replica_windows_base.test.exe", []string{"-test.v", "-check.v"}, []string{"--- FAIL: TestRemoveAllThenLinkOverOpenImage"}, nil},
	// Before the allocation map: buffered layer handles, the replaced
	// replica's files held open after Reload, and restore zero blocks
	// deallocated.
	{`extra\sparse_windows_map_base.test.exe`, "sparse_windows_map_base.test.exe", []string{"-test.v"}, []string{"--- FAIL: TestDirectFileBypassesTheCache"}, nil},
	{`extra\replica_windows_map_base.test.exe`, "replica_windows_map_base.test.exe", []string{"-test.v", "-check.v"}, []string{"--- FAIL: TestReloadReleasesReplacedReplica"}, nil},
	{`extra\backupstore_windows_base.test.exe`, "backupstore_windows_base.test.exe", []string{"-test.v"}, []string{"--- FAIL: TestFillZerosAllocatesTheBlock"}, nil},
	// Before layer files got their allocation map when created: O_TRUNC
	// kept the old map, and NTFS, which keeps a small file's data in its
	// file record, made a small unwritten layer look written without a map.
	// The replica suite runs without -check.v, so it names only failures.
	{`extra\sparse_windows_created_base.test.exe`, "sparse_windows_created_base.test.exe", []string{"-test.v"}, []string{"--- FAIL: TestOpenTruncateEmptiesTheLayer", "--- FAIL: TestRecreatedRestoreTargetIsAdopted"}, nil},
	{`extra\sparse_windows_created_base.test.exe`, "sparse_windows_created_base.test.exe", []string{"-test.v"}, []string{"--- FAIL: TestNewLayerIsEmptyAtAnySize"}, []string{"NTFS"}},
	{`extra\replica_windows_created_base.test.exe`, "replica_windows_created_base.test.exe", []string{"-test.v"}, []string{"replica_test.go:112: TestSuite.TestSnapshot", "replica_test.go:1203: TestSuite.TestForceRemoveDiffDisk"}, []string{"NTFS"}},
	// Before system backups were archived with archive/zip: the Windows
	// manager image has no zip or unzip binaries.
	{`extra\manager_controller_windows_base.test.exe`, "manager_controller_windows_base.test.exe", []string{"-test.v", "-check.v"}, []string{"--- FAIL: TestSystemBackupArchiveRoundTripsWithoutZipBinaries", "--- FAIL: TestUnpackSystemBackupMadeByZipBinary"}, []string{"NTFS"}},
	// Before RunFunc went through NewJoiner on Windows.
	{`extra\commonlibs_ns_windows_base.test.exe`, "commonlibs_ns_windows_base.test.exe", []string{"-test.v", "-check.v", "-test.run", "^TestRunFunc"}, []string{"--- FAIL: TestRunFuncUsesNewJoiner"}, []string{"NTFS"}},
	// Before NodeUnstageVolume logged out local iSCSI targets even when controller detach had cleared HostId.
	{`extra\manager_windowscsi_windows_base.test.exe`, "manager_windowscsi_windows_base.test.exe", []string{"-test.v"}, []string{"--- FAIL: TestNodeUnstageVolumeDisconnectsWhenControllerDetachingClearedHostID", "--- FAIL: TestNodeUnstageVolumeDisconnectsViaRegisteredPortalWhenVolumeAlreadyDeleted", "--- FAIL: TestNodeUnstageVolumeFailsWhenDisconnectLeavesActiveDisks"}, []string{"NTFS"}},
	// Before dynamic target deletion preserved monotonically unique gotgt SCSI TIDs.
	{`extra\im_target_windows_base.test.exe`, "im_target_windows_base.test.exe", []string{"-test.v"}, []string{"--- FAIL: TestManagerDeleteAndCreateDoesNotCollideTargetTID"}, []string{"NTFS"}},
	// Before SetDiskState cleared SAN-policy IsReadOnly before onlining pre-formatted and cloned disks.
	{`extra\csiproxy_disk_windows_base.test.exe`, "csiproxy_disk_windows_base.test.exe", []string{"-test.v"}, []string{"--- FAIL: TestSetDiskStateOnlineClearsReadOnlyBeforeOffline", "--- FAIL: TestSetDiskStateOfflineIsIdempotent", "--- FAIL: TestSetDiskStateOnlineResolvesReadOnlyClonedDiskCollision"}, []string{"NTFS"}},
}

// windowsNativeUnitScript copies a test binary from src on the media ISO (an
// empty src runs C:\LabQualification\<binary> as already placed) and runs it with its temporary files on dir. Go's os.TempDir calls
// GetTempPath2, which gives SYSTEM C:\Windows\SystemTemp whatever TMP says,
// so the binary runs as a local user from a scheduled task whose wrapper
// points TMP and TEMP at dir. The wrapper records the user's temp path, and
// the script fails unless it is dir.
func windowsNativeUnitScript(src, binary string, args []string, dir string) string {
	return fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$lh = (Get-Volume -FileSystemLabel LCLH).DriveLetter + ':\'
New-Item -ItemType Directory -Force C:\LabQualification | Out-Null
if ('%[1]s' -ne '') { Copy-Item ($lh + '%[1]s') C:\LabQualification\%[2]s -Force }
Remove-Item -Recurse -Force '%[4]s' -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force '%[4]s' | Out-Null
$user = 'lcunit'
$pwdFile = 'C:\LabQualification\lcunit.pwd'
if ((Get-LocalUser -Name $user -ErrorAction SilentlyContinue) -and (Test-Path $pwdFile)) {
  $password = (Get-Content -Raw $pwdFile).Trim()
} else {
  $password = [guid]::NewGuid().ToString() + 'Aa1!'
  $secure = ConvertTo-SecureString $password -AsPlainText -Force
  if (Get-LocalUser -Name $user -ErrorAction SilentlyContinue) {
    Set-LocalUser -Name $user -Password $secure
  } else {
    New-LocalUser -Name $user -Password $secure -PasswordNeverExpires | Out-Null
  }
  [IO.File]::WriteAllText($pwdFile, $password, [Text.Encoding]::ASCII)
}
if (-not (Get-LocalGroupMember -Group Administrators -Member $user -ErrorAction SilentlyContinue)) {
  Add-LocalGroupMember -Group Administrators -Member $user
}
$base = 'C:\LabQualification\%[2]s'
Remove-Item -Force "$base.out", "$base.rc", "$base.tmp" -ErrorAction SilentlyContinue
$wrapper = @"
@echo off
set "TMP=%[4]s"
set "TEMP=%[4]s"
cd /d "%[4]s"
powershell.exe -NoProfile -NonInteractive -Command "[IO.Path]::GetTempPath()" > "$base.tmp"
C:\LabQualification\%[2]s %[3]s > "$base.out" 2>&1
echo %%ERRORLEVEL%% > "$base.rc"
"@
[IO.File]::WriteAllText("$base.cmd", $wrapper, [Text.Encoding]::ASCII)
$task = 'lc-native-unit'
Unregister-ScheduledTask -TaskName $task -Confirm:$false -ErrorAction SilentlyContinue
$action = New-ScheduledTaskAction -Execute 'cmd.exe' -Argument "/c ""$base.cmd"""
for ($regTry = 0; ; $regTry++) {
  try {
    Register-ScheduledTask -TaskName $task -Action $action -User $user -Password $password -RunLevel Highest | Out-Null
    break
  } catch {
    if ($regTry -ge 4) { throw }
    $secure = ConvertTo-SecureString $password -AsPlainText -Force
    Set-LocalUser -Name $user -Password $secure
    Start-Sleep -Seconds 1
  }
}
Start-ScheduledTask -TaskName $task
$deadline = (Get-Date).AddMinutes(13)
while (-not (Test-Path "$base.rc")) {
  if ((Get-Date) -gt $deadline) {
    Stop-ScheduledTask -TaskName $task -ErrorAction SilentlyContinue
    Unregister-ScheduledTask -TaskName $task -Confirm:$false -ErrorAction SilentlyContinue
    if (Test-Path "$base.out") { Get-Content "$base.out" }
    Write-Error 'native unit test did not finish within 13 minutes'
  }
  Start-Sleep -Seconds 2
}
Start-Sleep -Seconds 1
Unregister-ScheduledTask -TaskName $task -Confirm:$false
$tmp = (Get-Content -Raw "$base.tmp").Trim()
if ($tmp.TrimEnd('\') -ne '%[4]s') { Write-Error "test user's temp path is $tmp, not %[4]s" }
$rc = [int](Get-Content -Raw "$base.rc").Trim()
"temp path of the test user: $tmp"
if ((Get-Item "$base.out").Length -le 262144) {
  [Console]::Out.Write((Get-Content -Raw "$base.out"))
} else {
  Get-Content "$base.out" | Where-Object { $_ -notmatch '^time="' }
  if ($rc -ne 0) {
    Get-Content "$base.out" -Tail 200
  }
}
Remove-Item -Recurse -Force '%[4]s' -ErrorAction SilentlyContinue
exit $rc
`, src, binary, cmdQuotedArgs(args), dir)
}

func TestMixedClusterWindowsNativeUnitTests(t *testing.T) {
	if os.Getenv("LABCONTAINERS_RUN_WINDOWS_UNIT") != "1" {
		t.Skip("set LABCONTAINERS_RUN_WINDOWS_UNIT=1 to run the native Windows unit tests")
	}
	_, _, h, _ := attachSavedMultiNodeSession(t, 70*time.Minute)

	t.Run("GoToolchain", func(t *testing.T) {
		h := h.forT(t)
		r := h.execRaw(MultiNodeWindowsNames[0], 2*time.Minute, h.psArgs(`$ErrorActionPreference = 'Stop'
Get-Content -Raw ((Get-Volume -FileSystemLabel LCLH).DriveLetter + ':\go-toolchain.txt')`)...)
		if r.GetExitCode() != 0 {
			t.Fatalf("reading go-toolchain.txt failed with exit %d: %s", r.GetExitCode(), r.GetStderr())
		}
		version, err := checkWindowsGoToolchain(string(r.GetStdout()))
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("engine, instance-manager and native unit test binaries built with %s:\n%s", version, r.GetStdout())
	})

	prepareWindowsNativeUnitVolumes(t, h, MultiNodeWindowsNames[0])
	for _, u := range windowsNativeUnitTests {
		for _, v := range windowsNativeUnitVolumes {
			t.Run(u.Name+"/"+v.Name, func(t *testing.T) {
				h := h.forT(t)
				r := h.execPSWithSpawnRetry(MultiNodeWindowsNames[0], 15*time.Minute, windowsNativeUnitScript(u.Binary, u.Binary, u.Args, v.Dir))
				t.Logf("%s on %s output:\n%s\n%s", u.Binary, v.Dir, r.GetStdout(), r.GetStderr())
				if r.GetExitCode() != 0 {
					t.Fatalf("%s on %s failed with exit %d", u.Binary, v.Dir, r.GetExitCode())
				}
			})
		}
	}
}

// TestMixedClusterWindowsNativeUnitRedBaseline runs the pre-fix builds from
// extra\ on every filesystem and requires them to fail in the named tests,
// so the green stage is known to exercise the defect it guards.
func TestMixedClusterWindowsNativeUnitRedBaseline(t *testing.T) {
	if os.Getenv("LABCONTAINERS_RUN_WINDOWS_UNIT_RED") != "1" {
		t.Skip("set LABCONTAINERS_RUN_WINDOWS_UNIT_RED=1 to run the pre-fix native Windows unit tests")
	}
	_, _, h, _ := attachSavedMultiNodeSession(t, 70*time.Minute)
	prepareWindowsNativeUnitVolumes(t, h, MultiNodeWindowsNames[0])
	for _, r := range windowsNativeUnitRedBaselines {
		for _, v := range windowsNativeUnitVolumes {
			if r.Volumes != nil && !slices.Contains(r.Volumes, v.Name) {
				continue
			}
			t.Run(r.Binary+"/"+v.Name, func(t *testing.T) {
				h := h.forT(t)
				res := h.execPSWithSpawnRetry(MultiNodeWindowsNames[0], 15*time.Minute, windowsNativeUnitScript(r.Src, r.Binary, r.Args, v.Dir))
				out := string(res.GetStdout())
				t.Logf("%s on %s exited %d, output:\n%s\n%s", r.Binary, v.Dir, res.GetExitCode(), out, res.GetStderr())
				if res.GetExitCode() == 0 {
					t.Fatalf("pre-fix %s passed on %s", r.Binary, v.Dir)
				}
				if !strings.Contains(out, "temp path of the test user: "+v.Dir) {
					t.Fatalf("pre-fix %s did not run with its temporary files on %s", r.Binary, v.Dir)
				}
				for _, want := range r.MustFail {
					if !strings.Contains(out, want) {
						t.Errorf("pre-fix %s on %s did not report %q", r.Binary, v.Dir, want)
					}
				}
			})
		}
	}
}

// TestNativeUnitOnKeptNode copies a locally built Windows test binary onto a
// Windows node and runs it like the native unit stage on NTFS and ReFS:
// LABCONTAINERS_UNIT_BINARY (local path), LABCONTAINERS_UNIT_ARGS and
// LABCONTAINERS_UNIT_NODE (default windows-1).
func TestNativeUnitOnKeptNode(t *testing.T) {
	local := os.Getenv("LABCONTAINERS_UNIT_BINARY")
	if local == "" {
		t.Skip("set LABCONTAINERS_UNIT_BINARY")
	}
	data, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Base(local)
	node := os.Getenv("LABCONTAINERS_UNIT_NODE")
	if node == "" {
		node = MultiNodeWindowsNames[0]
	}
	ctx, _, h, _ := attachSavedMultiNodeSession(t, 70*time.Minute)
	if err := h.lab.Node(node).Put(ctx, `C:\LabQualification\`+binary, 0755, data); err != nil {
		t.Fatal(err)
	}
	prepareWindowsNativeUnitVolumes(t, h, node)
	for _, v := range windowsNativeUnitVolumes {
		t.Run(v.Name, func(t *testing.T) {
			h := h.forT(t)
			r := h.execRaw(node, 15*time.Minute, h.psArgs(windowsNativeUnitScript("", binary, strings.Fields(os.Getenv("LABCONTAINERS_UNIT_ARGS")), v.Dir))...)
			t.Logf("%s on %s exited %d:\n%s\n%s", binary, v.Dir, r.GetExitCode(), r.GetStdout(), r.GetStderr())
			if r.GetExitCode() != 0 {
				t.Fatalf("%s on %s failed with exit %d", binary, v.Dir, r.GetExitCode())
			}
		})
	}
}

// cmdQuotedArgs double-quotes each argument for the cmd.exe wrapper, which
// otherwise reads ^ and | in a -test.run pattern.
func cmdQuotedArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = `"` + a + `"`
	}
	return strings.Join(quoted, " ")
}

// windowsReFSVolumeScript creates, attaches and mounts a ReFS VHDX with the
// given cluster size at C:\LabQualification\refs<n>k\. diskpart attaches it:
// once the Containers feature is installed, MSFT_DiskImage (Mount-DiskImage,
// Get-DiskImage) refuses SYSTEM with access denied.
func windowsReFSVolumeScript(cluster int) string {
	name := fmt.Sprintf("refs%dk", cluster/1024)
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$vhd = 'C:\LabQualification\%[1]s.vhdx'
$mount = 'C:\LabQualification\%[1]s\'
if (-not (Test-Path $vhd)) {
  "create vdisk file=$vhd maximum=4096 type=expandable" | Out-File -Encoding ascii C:\LabQualification\%[1]s-diskpart.txt
  diskpart /s C:\LabQualification\%[1]s-diskpart.txt | Out-Null
  if ($LASTEXITCODE -ne 0) { throw "diskpart failed to create $vhd" }
}
$disk = Get-Disk | Where-Object Location -eq $vhd
if ($null -eq $disk) {
  @("select vdisk file=$vhd", "attach vdisk") | Out-File -Encoding ascii C:\LabQualification\%[1]s-attach.txt
  diskpart /s C:\LabQualification\%[1]s-attach.txt | Out-Null
  if ($LASTEXITCODE -ne 0) { throw "diskpart failed to attach $vhd" }
  $disk = Get-Disk | Where-Object Location -eq $vhd
}
if ($null -eq $disk) { throw "$vhd is not attached" }
if ($disk.PartitionStyle -eq 'RAW') {
  Initialize-Disk -Number $disk.Number -PartitionStyle GPT
  $new = New-Partition -DiskNumber $disk.Number -UseMaximumSize
  Format-Volume -Partition $new -FileSystem ReFS -AllocationUnitSize %[2]d -NewFileSystemLabel 'LH%[3]s' -Confirm:$false | Out-Null
}
$part = Get-Partition -DiskNumber $disk.Number | Where-Object Type -eq 'Basic'
if ($part.AccessPaths -notcontains $mount) {
  New-Item -ItemType Directory -Force $mount | Out-Null
  Add-PartitionAccessPath -DiskNumber $part.DiskNumber -PartitionNumber $part.PartitionNumber -AccessPath $mount
}
$volume = Get-Volume -Partition $part
if ($volume.FileSystem -ne 'ReFS' -or $volume.AllocationUnitSize -ne %[2]d) {
  throw "$mount is $($volume.FileSystem) with $($volume.AllocationUnitSize)-byte clusters, not ReFS with %[2]d-byte clusters"
}
`, name, cluster, strings.ToUpper(name))
}

func prepareWindowsNativeUnitVolumes(t *testing.T, h *labExecHelper, node string) {
	t.Helper()
	for _, v := range windowsNativeUnitVolumes {
		if v.Cluster == 0 {
			continue
		}
		r := h.execRaw(node, 5*time.Minute, h.psArgs(windowsReFSVolumeScript(v.Cluster))...)
		if r.GetExitCode() != 0 {
			t.Fatalf("preparing the %s native unit volume failed with exit %d: %s\n%s", v.Name, r.GetExitCode(), r.GetStdout(), r.GetStderr())
		}
	}
}
