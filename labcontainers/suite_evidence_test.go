package labcontainers

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// suiteEvidenceCommands are the cluster state a failed suite is triaged
// from, run on linux-1. Each writes one file of the evidence directory.
func suiteEvidenceCommands(since time.Time) map[string]string {
	sinceTime := since.UTC().Format(time.RFC3339)
	return map[string]string{
		"nodes.txt":  "k0s kubectl get nodes -o wide; k0s kubectl describe nodes",
		"pods.txt":   "k0s kubectl get pods -A -o wide",
		"events.txt": "k0s kubectl get events -A --sort-by=.lastTimestamp -o wide",
		// Every longhorn.io resource, including backups, backup volumes,
		// backup targets, system backups, share managers and settings.
		"longhorn-resources.yaml": "k0s kubectl -n longhorn-system get $(k0s kubectl api-resources --api-group=longhorn.io -o name | paste -sd, -) -o yaml",
		"rustfs-pod.yaml":         "k0s kubectl -n default get deployment/longhorn-test-rustfs service/rustfs-service -o yaml; k0s kubectl -n default get pods -l app=longhorn-test-rustfs -o yaml",
		"rustfs-describe.txt":     "k0s kubectl -n default describe deployment/longhorn-test-rustfs; k0s kubectl -n default describe pods -l app=longhorn-test-rustfs",
		"rustfs.log":              "k0s kubectl -n default logs deployment/longhorn-test-rustfs --all-containers --timestamps --since-time=" + sinceTime,
		"rustfs-node.txt": `p=$(k0s kubectl -n default get pods -l app=longhorn-test-rustfs -o jsonpath='{.items[0].metadata.uid}')
echo "== pod $p emptyDir backing"; findmnt -T ` + K0sLinuxKubeletRoot + `/pods/$p; df -hT ` + K0sLinuxKubeletRoot + `/pods/$p
echo "== block devices"; lsblk -o NAME,SIZE,ROTA,TYPE,FSTYPE,MOUNTPOINTS
for q in /sys/block/vd*/queue; do echo "$q: rotational=$(cat $q/rotational) scheduler=$(cat $q/scheduler) max_sectors_kb=$(cat $q/max_sectors_kb)"; done
echo "== pressure"; for f in cpu io memory; do echo "$f: $(cat /proc/pressure/$f)"; done
echo "== processes"; ps -eo pid,pcpu,pmem,rss,etimes,args --sort=-pcpu | head -25
echo "== vmstat"; vmstat 1 5
echo "== diskstats"; cat /proc/diskstats`,
	}
}

// rustfsPutThroughputScript times 2 MiB PUTs, the size of a Longhorn backup
// block, against the lab's RustFS from the Robot runner Pod: one stream, then
// eight in parallel, as a Longhorn backup issues them. It uses its own
// bucket, which it removes, so the backupstore is untouched.
var rustfsPutThroughputScript = `k0s kubectl exec -i -n default ` + RobotRunnerPod + ` -- python3 - <<'PY'
import base64, concurrent.futures, json, os, subprocess, tempfile, time
import boto3
from botocore.config import Config

secret = json.loads(subprocess.check_output(["kubectl", "-n", "longhorn-system", "get", "secret", "rustfs-secret", "-o", "json"]))["data"]
d = {k: base64.b64decode(v).decode() for k, v in secret.items()}
verify = True
if d.get("AWS_CERT"):
    f = tempfile.NamedTemporaryFile("w", suffix=".pem", delete=False)
    f.write(d["AWS_CERT"])
    f.close()
    verify = f.name
s3 = boto3.client("s3", endpoint_url=d["AWS_ENDPOINTS"], aws_access_key_id=d["AWS_ACCESS_KEY_ID"],
                  aws_secret_access_key=d["AWS_SECRET_ACCESS_KEY"], region_name="us-east-1", verify=verify,
                  config=Config(max_pool_connections=16, retries={"max_attempts": 1}))
bucket = "labcontainers-put-throughput"
block = os.urandom(2 << 20)
s3.create_bucket(Bucket=bucket)
try:
    def put(i):
        t = time.monotonic()
        s3.put_object(Bucket=bucket, Key="b%04d" % i, Body=block)
        return time.monotonic() - t
    for name, workers, count in (("sequential", 1, 64), ("parallel-8", 8, 256)):
        start = time.monotonic()
        with concurrent.futures.ThreadPoolExecutor(workers) as ex:
            lat = sorted(ex.map(put, range(count)))
        wall = time.monotonic() - start
        print(json.dumps({"mode": name, "puts": count, "bytes": count * len(block), "seconds": round(wall, 3),
                          "MiB_per_s": round(count * 2 / wall, 2), "latency_p50_s": round(lat[len(lat) // 2], 4),
                          "latency_p99_s": round(lat[int(len(lat) * 0.99)], 4), "latency_max_s": round(lat[-1], 4)}))
finally:
    for page in s3.get_paginator("list_objects_v2").paginate(Bucket=bucket):
        for o in page.get("Contents", []):
            s3.delete_object(Bucket=bucket, Key=o["Key"])
    s3.delete_bucket(Bucket=bucket)
PY`

// collectSuiteEvidence records, for a failed suite, the logs of every
// longhorn-system Pod since the suite started (current and previous
// containers), the cluster and Longhorn state, RustFS's spec, logs, backing
// storage and PUT throughput, and the host's storage behind the lab disks.
func collectSuiteEvidence(h *labExecHelper, stateDir, name string, since time.Time) {
	h.t.Helper()
	outDir := filepath.Join(filepath.Clean(stateDir), "reports", "robot", name+"-evidence")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		h.t.Errorf("evidence dir %s: %v", outDir, err)
		return
	}
	write := func(file string, data []byte) {
		if err := os.WriteFile(filepath.Join(outDir, file), data, 0644); err != nil {
			h.t.Errorf("write evidence %s: %v", file, err)
		}
	}
	for file, script := range suiteEvidenceCommands(since) {
		r := h.execRaw("linux-1", 5*time.Minute, "sh", "-c", script)
		write(file, append(r.GetStdout(), r.GetStderr()...))
	}

	r := h.execRaw("linux-1", time.Minute, "sh", "-ec",
		`k0s kubectl -n longhorn-system get pods -o jsonpath='{range .items[*]}{.metadata.name}{" "}{range .spec.containers[*]}{.name}{","}{end}{" "}{range .status.containerStatuses[*]}{.restartCount}{","}{end}{"\n"}{end}'`)
	if r.GetExitCode() != 0 {
		h.t.Errorf("list longhorn-system pods: %s", r.GetStderr())
	}
	podsDir := filepath.Join(outDir, "longhorn-system")
	if err := os.MkdirAll(podsDir, 0755); err != nil {
		h.t.Errorf("evidence dir %s: %v", podsDir, err)
		return
	}
	for _, line := range strings.Split(strings.TrimSpace(string(r.GetStdout())), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pod := fields[0]
		for _, c := range strings.Split(strings.TrimSuffix(fields[1], ","), ",") {
			for _, previous := range []bool{false, true} {
				args := fmt.Sprintf("k0s kubectl -n longhorn-system logs %s -c %s --timestamps", pod, c)
				file := pod + "_" + c + ".log"
				if previous {
					args += " --previous"
					file = pod + "_" + c + ".previous.log"
				} else {
					args += " --since-time=" + since.UTC().Format(time.RFC3339)
				}
				lr := h.execRaw("linux-1", 5*time.Minute, "sh", "-c", args+" 2>&1 | gzip -c | base64 -w0")
				data, err := gunzipBase64(lr.GetStdout())
				if err != nil {
					h.t.Errorf("decode logs %s/%s: %v", pod, c, err)
					continue
				}
				if previous && bytes.Contains(data, []byte("previous terminated container")) && bytes.Contains(data, []byte("not found")) {
					continue
				}
				if err := os.WriteFile(filepath.Join(podsDir, file), data, 0644); err != nil {
					h.t.Errorf("write %s: %v", file, err)
				}
			}
		}
	}

	pr := h.execRaw("linux-1", 10*time.Minute, "sh", "-c", rustfsPutThroughputScript)
	write("rustfs-put-throughput.txt", append(pr.GetStdout(), pr.GetStderr()...))

	host, err := exec.Command("sh", "-c", hostLabDiskEvidenceScript).CombinedOutput()
	if err != nil {
		host = append(host, []byte("\n"+err.Error())...)
	}
	write("host-lab-disks.txt", host)
	h.t.Logf("wrote %s evidence to %s", name, outDir)
}

// hostLabDiskEvidenceScript records the host storage behind the lab VMs'
// disk images and the host's pressure while the suite failed.
const hostLabDiskEvidenceScript = `for d in /labcontainers-disks; do echo "== $d"; findmnt -T "$d"; df -hT "$d"; ls -la "$d"; done
echo "== qemu drives"; ps -eo pid,args | grep '[q]emu-system' | grep -o -- '-drive [^ ]*'
echo "== pressure"; for f in cpu io memory; do echo "$f: $(cat /proc/pressure/$f)"; done
echo "== load"; cat /proc/loadavg; grep -E 'MemAvailable|Dirty|Writeback:' /proc/meminfo`

func gunzipBase64(b []byte) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(zr)
}
