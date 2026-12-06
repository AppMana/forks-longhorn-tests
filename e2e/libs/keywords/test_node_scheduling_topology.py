import os
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

from keywords import node_keywords as node_keywords_module
from keywords import topology_keywords as topology_keywords_module

WORKERS = {
    "linux-2": "linux",
    "linux-3": "linux",
    "linux-4": "linux",
    "windows-1": "windows",
    "windows-2": "windows",
}
COMMON_RESOURCE = Path(__file__).resolve().parents[2] / "keywords" / "common.resource"


def kube_node(name):
    return SimpleNamespace(
        metadata=SimpleNamespace(name=name, labels={"kubernetes.io/os": WORKERS[name]}),
        status=SimpleNamespace(node_info=SimpleNamespace(operating_system=WORKERS[name])),
    )


class NodeSchedulingTopologyTest(unittest.TestCase):
    def setUp(self):
        core_api = mock.Mock()
        core_api.read_node.side_effect = kube_node
        patches = [
            mock.patch.object(topology_keywords_module.client, "CoreV1Api", return_value=core_api),
            mock.patch.object(node_keywords_module, "Node"),
            mock.patch.dict(os.environ, {"LONGHORN_TEST_TOPOLOGY": "linux"}),
        ]
        for p in patches:
            p.start()
            self.addCleanup(p.stop)
        os.environ.pop("LONGHORN_TOPOLOGY_FILE", None)
        os.environ.pop("LONGHORN_NODE_INVENTORY", None)
        self.keywords = node_keywords_module.node_keywords()
        self.node = self.keywords.node
        self.node.list_node_names_by_role.return_value = sorted(WORKERS)
        self.allow = {name: True for name in WORKERS}

        def set_node_scheduling(node_name, allowScheduling=True, retry=True):
            self.allow[node_name] = allowScheduling

        self.node.set_node_scheduling.side_effect = set_node_scheduling

    def schedulable_windows_nodes(self):
        return [name for name, allowed in self.allow.items() if allowed and WORKERS[name] == "windows"]

    def test_linux_profile_setup_disables_windows_workers(self):
        self.keywords.disable_topology_ineligible_node_scheduling()
        self.assertEqual([], self.schedulable_windows_nodes())
        self.assertTrue(all(self.allow[name] for name in ("linux-2", "linux-3", "linux-4")))

    def test_linux_profile_cleanup_keeps_windows_workers_disabled(self):
        self.keywords.disable_topology_ineligible_node_scheduling()
        self.keywords.disable_node_scheduling("linux-3")
        self.keywords.reset_node_scheduling()
        self.assertEqual([], self.schedulable_windows_nodes())
        self.assertTrue(all(self.allow[name] for name in ("linux-2", "linux-3", "linux-4")))

    def test_linux_profile_cleanup_disables_windows_workers_left_enabled(self):
        self.keywords.reset_node_scheduling()
        self.assertEqual([], self.schedulable_windows_nodes())

    def test_mixed_profile_cleanup_enables_every_worker(self):
        with mock.patch.dict(os.environ, {"LONGHORN_TEST_TOPOLOGY": "full"}):
            for name in WORKERS:
                self.allow[name] = False
            self.keywords.reset_node_scheduling()
        self.assertTrue(all(self.allow.values()))

    def test_setup_applies_topology_scheduling(self):
        text = COMMON_RESOURCE.read_text(encoding="utf-8")
        init = text.split("\nInit worker node variables\n", 1)[1].split("\n\n", 1)[0]
        self.assertIn("disable_topology_ineligible_node_scheduling", init)
        cleanup = text.split("\nCleanup test resources\n", 1)[1].split("\n\n", 1)[0]
        self.assertIn("reset_node_scheduling", cleanup)


if __name__ == "__main__":
    unittest.main()
