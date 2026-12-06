package labcontainers

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// windowsGoToolchainBinaries are the Windows binaries package_media.py
// records in go-toolchain.txt: the native unit tests and the engine and
// instance-manager executables the lab runs.
var windowsGoToolchainBinaries = []string{
	"sparse_windows.test.exe",
	"replica_windows.test.exe",
	"longhorn-a.exe",
	"longhorn-b.exe",
	"longhorn-instance-manager.exe",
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
func windowsNativeUnitScript(binary string, args []string, dir string) string {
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
`, binary, powerShellQuotedArgs(args), dir)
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

// powerShellQuotedArgs single-quotes each argument for a native call.
// Windows PowerShell splits a bare -test.v into -test and .v.
func powerShellQuotedArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", "''") + "'"
	}
	return strings.Join(quoted, " ")
}
