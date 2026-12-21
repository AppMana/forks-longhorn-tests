import json
import os
import urllib.request

from host.base import Base
from host.constant import NODE_REBOOT_DOWN_TIME_SECOND
from utility.utility import logging
from utility.utility import wait_for_cluster_ready


class Labcontainers(Base):
    """Host provider backed by an optional local Labcontainers control helper."""

    def __init__(self):
        nodes = {}
        mapping_path = os.getenv("LONGHORN_TEST_INSTANCE_MAPPING", "")
        if mapping_path and os.path.isfile(mapping_path):
            with open(mapping_path, "r", encoding="utf-8") as handle:
                nodes = json.load(handle)
        else:
            for node_name in os.getenv("LABCONTAINERS_NODE_NAMES", "linux-1,linux-2,linux-3,linux-4,windows-1,windows-2").split(","):
                if node_name.strip():
                    nodes[node_name.strip()] = node_name.strip()
        super().__init__(mapping=nodes)
        self._control_url = os.getenv("LABCONTAINERS_HOST_CONTROL_URL", "")

    def _call(self, action, **payload):
        if not self._control_url:
            raise RuntimeError("LABCONTAINERS_HOST_CONTROL_URL is required for VM power/reboot operations")
        body = json.dumps({"action": action, **payload}).encode("utf-8")
        req = urllib.request.Request(
            self._control_url,
            data=body,
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=300) as resp:
            data = json.loads(resp.read().decode("utf-8"))
        if not data.get("ok"):
            raise RuntimeError(data.get("error") or f"labcontainers host control {action} failed")
        return data

    def reboot_all_nodes(self, shut_down_time_in_sec=NODE_REBOOT_DOWN_TIME_SECOND):
        logging("Rebooting all Labcontainers VMs")
        self._call("reboot_all", downtimeSeconds=shut_down_time_in_sec)
        wait_for_cluster_ready()

    def reboot_node(self, node_name, shut_down_time_in_sec=NODE_REBOOT_DOWN_TIME_SECOND):
        logging(f"Rebooting Labcontainers VM {node_name}")
        self._call("reboot_node", node=node_name, downtimeSeconds=shut_down_time_in_sec)

    def reboot_all_worker_nodes(self, shut_down_time_in_sec=NODE_REBOOT_DOWN_TIME_SECOND):
        for node_name in self.node.list_node_names_by_role("worker"):
            self.reboot_node(node_name, shut_down_time_in_sec)

    def power_off_node(self, node_name, waiting=True):
        logging(f"Powering off Labcontainers VM {node_name}")
        self._call("power_off", node=node_name)
        if waiting:
            self.node.wait_for_node_down(node_name)

    def power_on_node(self, node_name):
        logging(f"Powering on Labcontainers VM {node_name}")
        self._call("power_on", node=node_name)
        self.node.wait_for_node_up(node_name)

    def create_snapshot(self, node_name):
        self._call("snapshot_create", node=node_name)

    def cleanup_snapshots(self):
        self._call("snapshot_cleanup")
