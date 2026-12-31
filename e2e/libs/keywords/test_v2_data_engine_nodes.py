import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

from node import node as node_module

OPT_OUT = "node.longhorn.io/disable-v2-data-engine"
WORKERS = {
    "linux-2": "linux",
    "linux-3": "linux",
    "linux-4": "linux",
    "windows-1": "windows",
    "windows-2": "windows",
}
COMMON_RESOURCE = Path(__file__).resolve().parents[2] / "keywords" / "common.resource"


class V2DataEngineNodesTest(unittest.TestCase):
    def setUp(self):
        self.labels = {
            name: {"kubernetes.io/os": os_name, **({OPT_OUT: "true"} if os_name == "windows" else {})}
            for name, os_name in WORKERS.items()
        }
        core_api = mock.Mock()
        core_api.read_node.side_effect = lambda name: SimpleNamespace(
            metadata=SimpleNamespace(name=name, labels=dict(self.labels[name]))
        )
        self.commands = []

        def kubectl(cmd):
            self.commands.append(cmd)
            assert cmd[:3] == ["kubectl", "label", "node"], cmd
            name, change = cmd[3], cmd[4]
            if change.endswith("-"):
                self.labels[name].pop(change[:-1], None)
            else:
                key, value = change.split("=", 1)
                self.labels[name][key] = value
            return ""

        patches = [
            mock.patch.object(node_module.client, "CoreV1Api", return_value=core_api),
            mock.patch.object(node_module, "subprocess_exec_cmd", side_effect=kubectl),
            mock.patch.object(node_module, "get_retry_count_and_interval", return_value=(1, 1)),
            mock.patch.object(node_module.Node, "all_nodes", sorted(WORKERS)),
            mock.patch.object(node_module.Node, "worker_nodes", sorted(WORKERS)),
        ]
        for p in patches:
            p.start()
            self.addCleanup(p.stop)
        self.node = node_module.Node()

    def test_v2_workers_exclude_nodes_that_opt_out(self):
        self.assertEqual(["linux-2", "linux-3", "linux-4"], self.node.list_v2_data_engine_worker_names())

    def test_v2_workers_include_a_linux_node_after_its_opt_out_is_removed(self):
        self.labels["linux-3"][OPT_OUT] = "true"
        self.assertEqual(["linux-2", "linux-4"], self.node.list_v2_data_engine_worker_names())
        del self.labels["linux-3"][OPT_OUT]
        self.assertEqual(["linux-2", "linux-3", "linux-4"], self.node.list_v2_data_engine_worker_names())

    def test_label_cleanup_keeps_the_windows_opt_out(self):
        self.node.cleanup_node_labels()
        for name, os_name in WORKERS.items():
            if os_name == "windows":
                self.assertEqual("true", self.labels[name].get(OPT_OUT), name)
            else:
                self.assertNotIn(OPT_OUT, self.labels[name], name)

    def test_label_cleanup_restores_a_removed_windows_opt_out_and_clears_linux(self):
        del self.labels["windows-2"][OPT_OUT]
        self.labels["linux-2"][OPT_OUT] = "true"
        self.node.cleanup_node_labels()
        self.assertEqual("true", self.labels["windows-2"][OPT_OUT])
        self.assertNotIn(OPT_OUT, self.labels["linux-2"])

    def test_enabling_v2_adds_block_disks_only_on_v2_workers(self):
        text = COMMON_RESOURCE.read_text()
        body = text.split("Enable v2 data engine and add block disks\n", 1)[1].split("\n\n", 1)[0]
        self.assertIn("get_v2_data_engine_worker_nodes", body)
        self.assertNotIn("get_worker_nodes", body)

    def test_disks_already_default_rejects_leftover_block_disk_when_v1(self):
        lh_node = SimpleNamespace(
            disks={
                "default-disk": SimpleNamespace(
                    path="/var/lib/longhorn/",
                    allowScheduling=True,
                    evictionRequested=False,
                ),
                "block-disk": SimpleNamespace(
                    path="/dev/disk/by-id/virtio-lc-lh-block",
                    allowScheduling=True,
                    evictionRequested=False,
                ),
            }
        )
        self.assertFalse(
            self.node._disks_already_default(lh_node, "v1", None),
            "v1 cleanup must remove leftover v2 block-disk before disabling v2-data-engine",
        )
        self.assertTrue(
            self.node._disks_already_default(lh_node, "v2", "/dev/disk/by-id/virtio-lc-lh-block")
        )


if __name__ == "__main__":
    unittest.main()
