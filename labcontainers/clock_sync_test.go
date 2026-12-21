package labcontainers

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// clockSkewBound is how far a guest clock may be from the host's. Longhorn
// and Kubernetes record times at one-second resolution, and Longhorn compares
// share-manager lease renewals and backup creation times taken on different
// nodes against each other.
const clockSkewBound = time.Second

// clockSyncWithin bounds how long the guests' time sources take to bring a
// clock within clockSkewBound after a VM starts.
const clockSyncWithin = 3 * time.Minute

// linuxChronyConfig makes every Linux guest follow the host clock through
// the KVM PTP clock, and lets linux-1 serve that time to the Windows guests,
// which have no PTP clock. makestep steps the clock at any offset over 0.1 s,
// at any time, since a VM restored or started from a checkpoint resumes with
// the clock it was saved with.
func linuxChronyConfig(serveDataSubnet bool) string {
	conf := "refclock PHC /dev/ptp_kvm poll 2 dpoll -2\nmakestep 0.1 -1\nrtcsync\ndriftfile /var/lib/chrony/chrony.drift\n"
	if serveDataSubnet {
		conf += "allow " + DataSubnet + "\n"
	}
	return conf
}

// linuxTimeSourceScript installs chrony from the media and starts it on the
// KVM PTP clock. It replaces systemd-timesyncd, which has no source in the
// isolated lab.
func linuxTimeSourceScript(node string) string {
	return fmt.Sprintf(`
modprobe ptp_kvm
echo ptp_kvm >/etc/modules-load.d/ptp_kvm.conf
udevadm settle
test -c /dev/ptp_kvm
mkdir -p /etc/chrony
cat >/etc/chrony/chrony.conf <<'CHRONY'
%sCHRONY
systemctl enable chrony
systemctl restart chrony
chronyc waitsync 60 0.1 0 1
`, linuxChronyConfig(node == "linux-1"))
}

// linuxTimeSourcePackagesScript swaps systemd-timesyncd for the chrony .deb
// staged on the media before the media's .debs are installed.
const linuxTimeSourcePackagesScript = `
apt-get purge -y systemd-timesyncd
`

// windowsTimeSourceScript makes w32time follow linux-1's chrony: it polls
// every 16 s and steps the clock whenever it is more than a second off, with
// no limit on the correction, so a guest started from a checkpoint with its
// clock far behind is corrected rather than refused.
func windowsTimeSourceScript() string {
	return fmt.Sprintf(`
$cfg='HKLM:\SYSTEM\CurrentControlSet\Services\W32Time\Config'
Set-ItemProperty $cfg -Name MaxPosPhaseCorrection -Type DWord -Value 0xFFFFFFFF
Set-ItemProperty $cfg -Name MaxNegPhaseCorrection -Type DWord -Value 0xFFFFFFFF
Set-ItemProperty $cfg -Name MaxAllowedPhaseOffset -Type DWord -Value 1
Set-ItemProperty $cfg -Name MinPollInterval -Type DWord -Value 4
Set-ItemProperty $cfg -Name MaxPollInterval -Type DWord -Value 4
Set-ItemProperty $cfg -Name UpdateInterval -Type DWord -Value 100
Set-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Services\W32Time\TimeProviders\NtpClient' -Name SpecialPollInterval -Type DWord -Value 16
sc.exe triggerinfo w32time delete | Out-Null
sc.exe config w32time start= auto | Out-Null
Restart-Service w32time
w32tm /config /manualpeerlist:'%s,0x9' /syncfromflags:manual /reliable:no /update
if ($LASTEXITCODE -ne 0) { throw "w32tm /config exited $LASTEXITCODE" }
`, LinuxNodeIP)
}

// guestClockArgv sets a guest clock to now. It is built for each attempt, so
// a guest whose agent answers late is set to the time it answered at.
func guestClockArgv(h *labExecHelper, node string, now time.Time) []string {
	if strings.HasPrefix(node, "windows") {
		return h.psArgs(fmt.Sprintf(`Set-TimeZone -Id UTC; Set-Date -Date ([DateTimeOffset]::FromUnixTimeMilliseconds(%d).UtcDateTime) | Out-Null`, now.UnixMilli()))
	}
	return []string{"date", "-u", "-s", fmt.Sprintf("@%d.%09d", now.Unix(), now.Nanosecond())}
}

// retryWithFreshTime calls try with the current time until it succeeds or
// the deadline passes.
func retryWithFreshTime(now func() time.Time, sleep func(time.Duration), within, interval time.Duration, try func(time.Time) bool) bool {
	deadline := now().Add(within)
	for now().Before(deadline) {
		if try(now()) {
			return true
		}
		sleep(interval)
	}
	return false
}

// setGuestClock sets node's clock to the host's.
func (h *labExecHelper) setGuestClock(node string, within time.Duration) error {
	h.t.Helper()
	if !retryWithFreshTime(time.Now, time.Sleep, within, 2*time.Second, func(now time.Time) bool {
		return h.execRaw(node, 30*time.Second, guestClockArgv(h, node, now)...).GetExitCode() == 0
	}) {
		return fmt.Errorf("timed out setting the clock on %s", node)
	}
	return nil
}

// guestClockSkew reads node's clock and returns how far it is outside the
// host's clock readings taken just before and after.
func (h *labExecHelper) guestClockSkew(node string) (time.Duration, error) {
	h.t.Helper()
	var argv []string
	if strings.HasPrefix(node, "windows") {
		argv = h.psArgs(`[DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds() * 1000000`)
	} else {
		argv = []string{"date", "-u", "+%s%N"}
	}
	before := time.Now()
	r := h.execRaw(node, 30*time.Second, argv...)
	after := time.Now()
	if r.GetExitCode() != 0 {
		return 0, fmt.Errorf("read clock on %s (exit %d): %s", node, r.GetExitCode(), r.GetStderr())
	}
	ns, err := strconv.ParseInt(strings.TrimSpace(string(r.GetStdout())), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("read clock on %s: %w", node, err)
	}
	return clockSkew(before, after, time.Unix(0, ns)), nil
}

// clockSkew is how far guest lies outside [before, after]: negative when the
// guest is behind the host, positive when it is ahead.
func clockSkew(before, after, guest time.Time) time.Duration {
	switch {
	case guest.Before(before):
		return guest.Sub(before)
	case guest.After(after):
		return guest.Sub(after)
	}
	return 0
}

// nodeClocksSynced waits until every node's clock is within clockSkewBound
// of the host's, and returns each node's last skew for those that are not
// within clockSyncWithin. Windows guests are asked to resync at once.
func (h *labExecHelper) nodeClocksSynced(nodes []string, when string) error {
	h.t.Helper()
	var wg sync.WaitGroup
	errs := make(chan error, len(nodes))
	for _, node := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			deadline := time.Now().Add(clockSyncWithin)
			var last time.Duration
			var lastErr error
			for time.Now().Before(deadline) {
				if strings.HasPrefix(node, "windows") {
					h.execRaw(node, 30*time.Second, "w32tm", "/resync", "/force")
				}
				last, lastErr = h.guestClockSkew(node)
				if lastErr == nil && last.Abs() <= clockSkewBound {
					h.t.Logf("%s clock within %v of the host %s (skew %v)", node, clockSkewBound, when, last)
					return
				}
				time.Sleep(5 * time.Second)
			}
			errs <- fmt.Errorf("%s clock not within %v of the host %v %s: skew %v, err %v", node, clockSkewBound, clockSyncWithin, when, last, lastErr)
		}()
	}
	wg.Wait()
	close(errs)
	var all []error
	for err := range errs {
		all = append(all, err)
	}
	return errors.Join(all...)
}

// waitNodeClocksSynced fails the test unless nodeClocksSynced succeeds.
func (h *labExecHelper) waitNodeClocksSynced(nodes []string, when string) {
	h.t.Helper()
	if err := h.nodeClocksSynced(nodes, when); err != nil {
		h.t.Fatal(err)
	}
}

// resyncStartedNode sets the clock of a node the Robot suites powered on,
// restores its data plane network, and waits for its time source to hold the
// clock within clockSkewBound.
func (h *labExecHelper) resyncStartedNode(node string) error {
	h.t.Helper()
	within := 3 * time.Minute
	if strings.HasPrefix(node, "windows") {
		if err := h.waitWindowsAgentReady(node, "after power-on"); err != nil {
			return err
		}
		within = 2 * time.Minute
	}
	if err := h.setGuestClock(node, within); err != nil {
		return err
	}
	if !strings.HasPrefix(node, "windows") {
		if r := h.execRaw(node, 30*time.Second, "/usr/local/sbin/lab-net-up.sh"); r.GetExitCode() != 0 {
			return fmt.Errorf("lab-net-up on %s (exit %d): %s", node, r.GetExitCode(), r.GetStderr())
		}
	}
	return h.nodeClocksSynced([]string{node}, "after power-on")
}

// TestRetryWithFreshTimeUsesTheTimeOfTheSuccessfulAttempt covers a guest
// agent that answers only after the VM has booted: the clock must be set to
// the time of the attempt that ran, not the time the retries began. Setting
// it to the earlier time left linux-2 57 s and linux-4 45 s behind after the
// Robot suites power-cycled them.
func TestRetryWithFreshTimeUsesTheTimeOfTheSuccessfulAttempt(t *testing.T) {
	clock := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }
	sleep := func(d time.Duration) { clock = clock.Add(d) }
	var set []time.Time
	ok := retryWithFreshTime(now, sleep, 3*time.Minute, 20*time.Second, func(at time.Time) bool {
		set = append(set, at)
		return len(set) == 3
	})
	if !ok {
		t.Fatal("retry gave up")
	}
	if want := clock; !set[2].Equal(want) {
		t.Fatalf("clock set to %v, want the time of the successful attempt %v", set[2], want)
	}
	if set[2].Sub(set[0]) != 40*time.Second {
		t.Fatalf("attempts at %v", set)
	}
}

func TestClockSkew(t *testing.T) {
	before := time.Date(2026, 12, 8, 0, 0, 10, 0, time.UTC)
	after := before.Add(300 * time.Millisecond)
	for _, tc := range []struct {
		guest time.Time
		want  time.Duration
	}{
		{before.Add(-57 * time.Second), -57 * time.Second},
		{before.Add(100 * time.Millisecond), 0},
		{after.Add(2 * time.Second), 2 * time.Second},
	} {
		if got := clockSkew(before, after, tc.guest); got != tc.want {
			t.Errorf("clockSkew(guest %v) = %v, want %v", tc.guest, got, tc.want)
		}
	}
}

// TestLabNodesRunATimeSource keeps a time source on every guest: chrony on
// the KVM PTP clock on Linux, serving linux-1's time to the Windows guests'
// w32time. Without one, guest clocks drift apart after VM restores and power
// cycles, and Longhorn's cross-node lease and retention checks misfire.
func TestLabNodesRunATimeSource(t *testing.T) {
	if !strings.Contains(MultiNodeTopologyRevision, "-chrony") {
		t.Errorf("base checkpoints from before the time source must not be restored; MultiNodeTopologyRevision %q lacks -chrony", MultiNodeTopologyRevision)
	}
	media, err := os.ReadFile("package_media.py")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(media), " chrony ") {
		t.Error("the media must stage the chrony .deb for the Linux guests")
	}
	if !strings.Contains(linuxChronyConfig(true), "allow "+DataSubnet) || strings.Contains(linuxChronyConfig(false), "allow ") {
		t.Error("only linux-1 serves time to the data subnet")
	}
	bootstrap := linuxBootstrapScript("linux-2", LinuxNode2IP)
	for _, want := range []string{linuxTimeSourcePackagesScript, "refclock PHC /dev/ptp_kvm", "chronyc waitsync"} {
		if !strings.Contains(bootstrap, want) {
			t.Errorf("Linux bootstrap missing %q", want)
		}
	}
	if strings.Index(bootstrap, linuxTimeSourcePackagesScript) > strings.Index(bootstrap, "dpkg -i /mnt/longhorn/debs/") {
		t.Error("systemd-timesyncd must be purged before chrony is installed")
	}
	post := windowsPostRebootScript("2026-01-01T00:00:00Z", WindowsNodeIP)
	if !strings.Contains(post, "/manualpeerlist:'"+LinuxNodeIP+",0x9'") {
		t.Errorf("Windows guests must sync w32time from linux-1:\n%s", post)
	}
	if !slices.Contains(MultiNodeLinuxNames, "linux-1") {
		t.Fatal("linux-1 serves the lab's time")
	}
}

// TestMixedClusterClocksSyncedAfterPowerCycle checks every guest clock
// against the host's, then power-cycles linux-2 and windows-2 the way the
// Robot suites' host control does and checks their clocks again.
func TestMixedClusterClocksSyncedAfterPowerCycle(t *testing.T) {
	_, _, h, _ := attachSavedMultiNodeSession(t, 30*time.Minute)
	all := append(slices.Clone(MultiNodeLinuxNames), MultiNodeWindowsNames...)
	h.waitNodeClocksSynced(all, "on the kept session")
	for _, node := range []string{"linux-2", "windows-2"} {
		t.Run(node, func(t *testing.T) {
			h := h.forT(t)
			if err := h.lab.Node(node).PowerOff(h.ctx); err != nil {
				t.Fatalf("power off %s: %v", node, err)
			}
			time.Sleep(30 * time.Second)
			if err := h.lab.Node(node).Start(h.ctx); err != nil {
				t.Fatalf("start %s: %v", node, err)
			}
			h.ensureSwitchBridge()
			if err := h.resyncStartedNode(node); err != nil {
				t.Fatal(err)
			}
		})
	}
	h.waitAllK8sNodesReady(10 * time.Minute)
}
