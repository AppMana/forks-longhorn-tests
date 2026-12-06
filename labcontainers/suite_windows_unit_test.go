package labcontainers

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// windowsNativeUnitTests are Go test binaries cross-compiled onto the media
// ISO. They exercise file semantics that only Windows enforces, such as
// removing, hard linking and renaming files that are still open.
var windowsNativeUnitTests = []struct {
	Name   string
	Binary string
	Args   string
}{
	{"SparseTools", "sparse_windows.test.exe", "-test.v"},
	{"EngineReplica", "replica_windows.test.exe", "-test.v -check.v"},
}

// windowsNativeUnitVolumes are the filesystems Windows replicas use: NTFS on
// C: and the ReFS volume on R:.
var windowsNativeUnitVolumes = []struct {
	Name string
	Dir  string
}{
	{"NTFS", `C:\LabQualification\unit-tmp`},
	{"ReFS", `R:\longhorn\unit-tmp`},
}

// windowsNativeUnitScript copies a test binary from the media ISO and runs it
// with its temporary files on dir.
func windowsNativeUnitScript(binary, args, dir string) string {
	return fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$lh = (Get-Volume -FileSystemLabel LCLH).DriveLetter + ':\'
New-Item -ItemType Directory -Force C:\LabQualification | Out-Null
Copy-Item ($lh + '%[1]s') C:\LabQualification\%[1]s -Force
Remove-Item -Recurse -Force '%[3]s' -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force '%[3]s' | Out-Null
$env:TMP = '%[3]s'
$env:TEMP = '%[3]s'
Push-Location '%[3]s'
& C:\LabQualification\%[1]s %[2]s
$rc = $LASTEXITCODE
Pop-Location
Remove-Item -Recurse -Force '%[3]s' -ErrorAction SilentlyContinue
exit $rc
`, binary, args, dir)
}

func TestMixedClusterWindowsNativeUnitTests(t *testing.T) {
	if os.Getenv("LABCONTAINERS_RUN_WINDOWS_UNIT") != "1" {
		t.Skip("set LABCONTAINERS_RUN_WINDOWS_UNIT=1 to run the native Windows unit tests")
	}
	_, _, h, _ := attachSavedMultiNodeSession(t, 70*time.Minute)

	for _, u := range windowsNativeUnitTests {
		for _, v := range windowsNativeUnitVolumes {
			t.Run(u.Name+"/"+v.Name, func(t *testing.T) {
				h := h.forT(t)
				r := h.execRaw(MultiNodeWindowsNames[0], 15*time.Minute, h.psArgs(windowsNativeUnitScript(u.Binary, u.Args, v.Dir))...)
				t.Logf("%s on %s output:\n%s\n%s", u.Binary, v.Dir, r.GetStdout(), r.GetStderr())
				if r.GetExitCode() != 0 {
					t.Fatalf("%s on %s failed with exit %d", u.Binary, v.Dir, r.GetExitCode())
				}
			})
		}
	}
}
