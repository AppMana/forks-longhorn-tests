import json
import tempfile
import unittest
from pathlib import Path

import yaml

from topology import (
    load_node_inventory,
    replica_ineligible_nodes,
    select_nodes_for_operating_systems,
    select_nodes_for_requirements,
)


TOPOLOGIES = Path(__file__).resolve().parents[2] / "topologies.yaml"


class TopologySelectionTest(unittest.TestCase):
    def test_windows_engine_with_mixed_replicas(self):
        selected = select_nodes_for_operating_systems(
            ["windows", "windows", "linux"],
            {
                "linux-b": "linux",
                "windows-b": "windows",
                "windows-a": "windows",
                "linux-a": "linux",
            },
        )
        self.assertEqual(["windows-a", "windows-b", "linux-a"], selected)

    def test_missing_role_node_fails(self):
        with self.assertRaisesRegex(AssertionError, "another node matching"):
            select_nodes_for_operating_systems(
                ["windows", "windows"], {"windows-a": "windows"}
            )

    def test_filesystem_requirement_selects_refs_node(self):
        selected = select_nodes_for_requirements(
            [{"os": "windows", "filesystem": "refs"}],
            {
                "windows-ntfs": {"os": "windows", "filesystem": "ntfs"},
                "windows-refs": {"os": "windows", "filesystem": "refs"},
            },
        )
        self.assertEqual(["windows-refs"], selected)

    def test_linux_profile_keeps_replicas_off_windows_workers(self):
        profile = yaml.safe_load(TOPOLOGIES.read_text(encoding="utf-8"))["profiles"]["linux"]
        nodes = {
            "linux-2": {"os": "linux"},
            "linux-3": {"os": "linux"},
            "linux-4": {"os": "linux"},
            "windows-1": {"os": "windows"},
            "windows-2": {"os": "windows"},
        }
        self.assertEqual(["windows-1", "windows-2"], replica_ineligible_nodes(profile, nodes))

    def test_mixed_profiles_allow_replicas_on_every_worker(self):
        profiles = yaml.safe_load(TOPOLOGIES.read_text(encoding="utf-8"))["profiles"]
        nodes = {"linux-2": {"os": "linux"}, "windows-1": {"os": "windows"}}
        for name in ("full", "linux-mixed-replicas", "windows-mixed-replicas"):
            self.assertEqual([], replica_ineligible_nodes(profiles[name], nodes), name)

    def test_load_node_inventory_rejects_unknown_schema(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "inventory.json"
            path.write_text(json.dumps({"schema_version": 2, "nodes": {}}))
            with self.assertRaisesRegex(AssertionError, "invalid node inventory"):
                load_node_inventory(path)


if __name__ == "__main__":
    unittest.main()
