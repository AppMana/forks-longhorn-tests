package labcontainers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeRobotRunSh stands in for run.sh: like a Robot keyword whose retry loop
// catches the ExecutionFailed the first SIGINT raises, it keeps running after
// one SIGINT, and like Robot it stops on the second.
const fakeRobotRunSh = `#!/bin/sh
n=0
trap 'n=$((n+1)); echo "INT $n" >>"$SIGLOG"; if [ "$n" -ge 2 ]; then exit 253; fi' INT
while :; do sleep 0.1; done
`

// TestRobotScriptSendsSecondSIGINTBeforeKill runs robotScript against a run.sh
// that survives the first SIGINT: Robot must get a second SIGINT, which stops
// it, before anything kills it.
func TestRobotScriptSendsSecondSIGINTBeforeKill(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "run.sh"), []byte(fakeRobotRunSh), 0755); err != nil {
		t.Fatal(err)
	}
	sigLog := filepath.Join(work, "signals")
	const duration, grace = 1 * time.Second, 3 * time.Second

	cmd := exec.Command("sh", "-c", robotScript(filepath.Join(work, "report"), "linux", duration, grace, "-s", "suite"))
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "SIGLOG="+sigLog)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	elapsed := time.Since(start)

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 253 {
		t.Fatalf("robot script exit = %v, want 253 from Robot stopping on the second SIGINT (elapsed %v)\n%s", err, elapsed, out)
	}
	got, err := os.ReadFile(sigLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "INT 1\nINT 2" {
		t.Fatalf("run.sh received %q, want two SIGINTs", got)
	}
	if elapsed < duration+grace {
		t.Fatalf("second SIGINT came %v after start, before the %v grace after the deadline", elapsed, grace)
	}
}

// TestRobotScriptKillsRobotThatIgnoresSIGINT bounds the stop: a run.sh that
// ignores SIGINT entirely is killed after the second grace period.
func TestRobotScriptKillsRobotThatIgnoresSIGINT(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "run.sh"), []byte("#!/bin/sh\ntrap '' INT\nwhile :; do sleep 0.1; done\n"), 0755); err != nil {
		t.Fatal(err)
	}
	const duration, grace = 1 * time.Second, 2 * time.Second

	cmd := exec.Command("sh", "-c", robotScript(filepath.Join(work, "report"), "linux", duration, grace, "-s", "suite"))
	cmd.Dir = work
	start := time.Now()
	out, err := cmd.CombinedOutput()
	elapsed := time.Since(start)

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 137 {
		t.Fatalf("robot script exit = %v, want 137 from SIGKILL (elapsed %v)\n%s", err, elapsed, out)
	}
	if elapsed < duration+2*grace || elapsed > duration+2*grace+5*time.Second {
		t.Fatalf("killed after %v, want %v after start", elapsed, duration+2*grace)
	}
}

// TestRobotScriptReturnsRobotStatusBeforeDeadline keeps Robot's own exit
// status, the number of failed tests, when it finishes in time, and does not
// wait for the stop timer.
func TestRobotScriptReturnsRobotStatusBeforeDeadline(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "run.sh"), []byte("#!/bin/sh\necho done\nexit 3\n"), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", robotScript(filepath.Join(work, "report"), "linux", time.Minute, time.Minute, "-s", "suite"))
	cmd.Dir = work
	start := time.Now()
	out, err := cmd.CombinedOutput()
	elapsed := time.Since(start)

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("robot script exit = %v, want Robot's 3\n%s", err, out)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("robot script took %v after Robot exited", elapsed)
	}
	if !strings.Contains(string(out), "done") {
		t.Fatalf("console log tail missing Robot output:\n%s", out)
	}
}
