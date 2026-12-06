package labcontainers

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// strictLocalDrainNode is the Linux Longhorn worker drained by the
// strict-local drain case. It holds no harness components.
var strictLocalDrainNode = LinuxWorkerNames[1]

// strictLocalDrainScript attaches a single-replica strict-local volume on
// node, cordons the node with node-drain-policy
// block-for-eviction-if-contains-last-replica and keeps the pod attached for a
// minute, as a drain that waits on other workloads does, then drains the pod,
// uncordons the node and deletes the claim. After the uncordon the volume must be back to exactly one replica,
// detach and be reclaimed. skipSetting, when non-empty, is written to
// skip-strict-local-volume-eviction-on-node-drain first; with it set, no second
// replica may appear even while the node is cordoned.
func strictLocalDrainScript(name, node, skipSetting string) string {
	setSkip := ""
	if skipSetting != "" {
		setSkip = fmt.Sprintf(`k0s kubectl -n longhorn-system patch settings.longhorn.io skip-strict-local-volume-eviction-on-node-drain --type merge -p '{"value":"%s"}'
`, skipSetting)
	}
	return fmt.Sprintf(`
n=%[1]s
node=%[2]s
replica_count() {
  k0s kubectl -n longhorn-system get replicas.longhorn.io -l longhornvolume="$vol" --no-headers 2>/dev/null | wc -l
}
fail() {
  echo "FAIL: $*" >&2
  k0s kubectl -n longhorn-system get volumes.longhorn.io,replicas.longhorn.io -l longhornvolume="$vol" -o wide >&2 || true
  k0s kubectl get volumeattachments.storage.k8s.io -o wide >&2 || true
  k0s kubectl uncordon "$node" >/dev/null 2>&1 || true
  exit 1
}

k0s kubectl -n longhorn-system patch settings.longhorn.io node-drain-policy --type merge -p '{"value":"block-for-eviction-if-contains-last-replica"}'
%[3]s
cat <<EOF | k0s kubectl apply -f -
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: $n
provisioner: driver.longhorn.io
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
parameters:
  numberOfReplicas: "1"
  dataLocality: strict-local
  fsType: ext4
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $n
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: $n
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: $n
  namespace: default
  labels:
    app: $n
spec:
  nodeSelector:
    kubernetes.io/hostname: $node
  containers:
  - name: app
    image: docker.io/library/alpine:3.20
    imagePullPolicy: Never
    command: ["sh", "-ec", "echo strict-local >/data/f && sync && sleep 3600"]
    volumeMounts:
    - name: data
      mountPath: /data
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: $n
EOF
k0s kubectl -n default wait --for=condition=Ready pod/$n --timeout=300s
vol=$(k0s kubectl -n default get pvc $n -o jsonpath='{.spec.volumeName}')
[ "$(replica_count)" -eq 1 ] || fail "volume $vol starts with $(replica_count) replicas"

k0s kubectl cordon "$node"
max=1
for i in $(seq 1 12); do
  c=$(replica_count); [ "$c" -gt "$max" ] && max=$c
  sleep 5
done
echo "strict-local volume $vol had up to $max replica CRs while $node was cordoned with its pod attached"
if [ -n "%[4]s" ]; then
  [ "$max" -eq 1 ] || fail "strict-local volume $vol had $max replica CRs while $node was cordoned"
fi
k0s kubectl drain "$node" --ignore-daemonsets --delete-emptydir-data --force --pod-selector=app=$n --timeout=300s \
  || fail "drain of $node did not evict pod $n"
k0s kubectl uncordon "$node"
for i in $(seq 1 36); do
  [ "$(replica_count)" -eq 1 ] && break
  sleep 5
done
[ "$(replica_count)" -eq 1 ] || fail "strict-local volume $vol still has $(replica_count) replica CRs 3 minutes after uncordon"

k0s kubectl -n default delete pvc $n --wait=false
for i in $(seq 1 60); do
  if ! k0s kubectl get pv "$vol" >/dev/null 2>&1 \
     && ! k0s kubectl get volumeattachments.storage.k8s.io -o jsonpath='{.items[*].spec.source.persistentVolumeName}' | grep -qw "$vol"; then
    break
  fi
  sleep 5
done
k0s kubectl get pv "$vol" >/dev/null 2>&1 && fail "PV $vol was not reclaimed after the drain"
k0s kubectl delete sc $n
echo "strict-local volume $vol kept one replica, detached and was reclaimed"
`, name, node, setSkip, skipSetting)
}

// TestMixedClusterStrictLocalDrainDetach drains a node holding an attached
// strict-local volume under the production node-drain policy. Upstream
// v1.13.0 creates an unschedulable second replica, after which the
// strict-local VolumeAttachment validator refuses the detach forever
// (longhorn/longhorn#8753).
func TestMixedClusterStrictLocalDrainDetach(t *testing.T) {
	if os.Getenv("LABCONTAINERS_RUN_STRICT_LOCAL_DRAIN") != "1" {
		t.Skip("set LABCONTAINERS_RUN_STRICT_LOCAL_DRAIN=1 to run the strict-local drain case")
	}
	_, _, h, meta := attachSavedMultiNodeSession(t, 40*time.Minute)
	restoreCleanLH1130IfRequested(t, h, meta)

	t.Run("DefaultSettings", func(t *testing.T) {
		h := h.forT(t)
		h.run("linux-1", 15*time.Minute, "sh", "-ec", strictLocalDrainScript("strict-local-drain", strictLocalDrainNode, ""))
	})
	t.Run("SkipStrictLocalEviction", func(t *testing.T) {
		h := h.forT(t)
		h.run("linux-1", 15*time.Minute, "sh", "-ec", strictLocalDrainScript("strict-local-drain-skip", strictLocalDrainNode, "true"))
	})
}
