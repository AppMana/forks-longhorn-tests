import json
import types
import unittest
from unittest import mock

from keywords.volume_keywords import volume_keywords
from metrics import metrics as metrics_module
from volume.crd import CRD as VolumeCRD


class RWXMixedOSHelpersTest(unittest.TestCase):

    def test_replica_locality_filters_ineligible_mixed_os_workers(self):
        vk = volume_keywords.__new__(volume_keywords)
        vk.node = mock.Mock()
        vk.node.list_node_names_by_role.return_value = [
            "linux-2", "linux-3", "linux-4", "windows-1", "windows-2",
        ]
        vk.volume = mock.Mock()
        vk.volume.get.return_value = {"spec": {"nodeID": "linux-2"}}

        fake_topo = mock.Mock()
        fake_topo.select_topology_nodes.return_value = ["linux-2", "linux-3", "linux-4"]
        with mock.patch("keywords.volume_keywords.topology_keywords", return_value=fake_topo):
            nodes = vk.get_node_ids_by_replica_locality("vol-0", "replica node")

        self.assertEqual(nodes, ["linux-3", "linux-4"])

    def test_delete_replica_skips_when_replica_already_removed(self):
        crd = VolumeCRD.__new__(VolumeCRD)
        crd.obj_api = mock.Mock()
        crd.obj_api.list_namespaced_custom_object.return_value = {"items": []}

        crd.delete_replica("vol-0", "linux-4")
        crd.obj_api.delete_namespaced_custom_object.assert_not_called()

    def test_resource_usage_falls_back_to_kubelet_stats_summary(self):
        ready_node = types.SimpleNamespace(
            metadata=types.SimpleNamespace(name="linux-2"),
            status=types.SimpleNamespace(
                conditions=[types.SimpleNamespace(type="Ready", status="True")]
            ),
        )
        down_node = types.SimpleNamespace(
            metadata=types.SimpleNamespace(name="linux-3"),
            status=types.SimpleNamespace(
                conditions=[types.SimpleNamespace(type="Ready", status="False")]
            ),
        )
        summary_payload = json.dumps({
            "pods": [
                {
                    "podRef": {"name": "longhorn-manager-abc", "namespace": "longhorn-system"},
                    "cpu": {"usageNanoCores": 25_000_000},
                    "memory": {"workingSetBytes": 128 * 1024 * 1024},
                },
                {
                    "podRef": {"name": "share-manager-pvc-1", "namespace": "longhorn-system"},
                    "cpu": {"usageNanoCores": 10_000_000},
                    "memory": {"workingSetBytes": 64 * 1024 * 1024},
                },
            ]
        })

        def fake_exec(cmd, **kwargs):
            if "kubectl top pod" in cmd:
                raise Exception("error: Metrics API not available")
            if "/api/v1/nodes/linux-2/proxy/stats/summary" in cmd:
                return summary_payload
            raise AssertionError(f"unexpected command: {cmd}")

        fake_core = mock.Mock()
        fake_core.list_node.return_value = types.SimpleNamespace(items=[ready_node, down_node])
        fake_builtin = mock.Mock()
        fake_builtin.get_variable_value.return_value = None

        with mock.patch.object(metrics_module, "subprocess_exec_cmd", side_effect=fake_exec), \
             mock.patch.object(metrics_module.client, "CoreV1Api", return_value=fake_core), \
             mock.patch.object(metrics_module, "BuiltIn", return_value=fake_builtin), \
             mock.patch.object(metrics_module, "get_longhorn_namespace", return_value="longhorn-system"):
            usage = metrics_module.get_longhorn_components_memory_cpu_usage()

        self.assertEqual(usage["longhorn-manager"]["cpu"], 25.0)
        self.assertEqual(usage["longhorn-manager"]["memory"], 128.0)
        self.assertEqual(usage["share-manager"]["cpu"], 10.0)
        self.assertEqual(usage["share-manager"]["memory"], 64.0)
        fake_builtin.set_global_variable.assert_called_once()


if __name__ == "__main__":
    unittest.main()
