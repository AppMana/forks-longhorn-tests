import unittest
from types import SimpleNamespace
from unittest import mock

from keywords import snapshot_keywords as snapshot_keywords_module
from replica import crd as replica_crd


class SnapshotSizeDiagnosticsTest(unittest.TestCase):
    def setUp(self):
        patches = [
            mock.patch.object(snapshot_keywords_module, "Snapshot"),
            mock.patch.object(snapshot_keywords_module, "Replica"),
            mock.patch.object(snapshot_keywords_module, "get_retry_count_and_interval", return_value=(1, 0)),
        ]
        for p in patches:
            p.start()
            self.addCleanup(p.stop)
        self.keywords = snapshot_keywords_module.snapshot_keywords()
        self.keywords.snapshot.get.return_value = SimpleNamespace(size="256573440")
        self.keywords.snapshot.get_volume_head.return_value = SimpleNamespace(size="256573440")
        self.replica = snapshot_keywords_module.Replica.return_value

    def test_failed_size_checks_log_replica_image_sizes(self):
        checks = [
            lambda: self.keywords.snapshot_size_should_be_greater_than("vol-0", "3", "256Mi"),
            lambda: self.keywords.snapshot_size_should_be_less_than("vol-0", "3", "64Mi"),
            lambda: self.keywords.volume_head_size_should_be_greater_than("vol-0", "256Mi"),
            lambda: self.keywords.volume_head_size_should_be_less_than("vol-0", "64Mi"),
        ]
        for check in checks:
            self.replica.log_image_file_sizes.reset_mock()
            with self.assertRaises(AssertionError):
                check()
            self.replica.log_image_file_sizes.assert_called_once_with("vol-0")

    def test_diagnostics_failure_keeps_size_assertion(self):
        self.replica.log_image_file_sizes.side_effect = RuntimeError("node unreachable")
        with self.assertRaisesRegex(AssertionError, "should be greater than"):
            self.keywords.snapshot_size_should_be_greater_than("vol-0", "3", "256Mi")

    def test_passing_size_check_collects_nothing(self):
        self.keywords.snapshot_size_should_be_greater_than("vol-0", "3", "64Mi")
        self.replica.log_image_file_sizes.assert_not_called()


class ReplicaImageFileSizesTest(unittest.TestCase):
    def test_lists_apparent_and_allocated_size_of_each_linux_replica_image(self):
        replicas = [
            {"metadata": {"name": "r-a"}, "spec": {"nodeID": "linux-2", "diskPath": "/var/lib/longhorn/", "dataDirectoryName": "vol-0-aaaa"}},
            {"metadata": {"name": "r-b"}, "spec": {"nodeID": "linux-3", "diskPath": "/var/lib/longhorn", "dataDirectoryName": "vol-0-bbbb"}},
        ]
        with mock.patch.object(replica_crd.client, "CustomObjectsApi"), \
                mock.patch.object(replica_crd, "get_retry_count_and_interval", return_value=(1, 0)), \
                mock.patch.object(replica_crd, "NodeExec") as node_exec, \
                mock.patch.object(replica_crd, "logging") as log:
            node_exec.return_value.operating_system = "linux"
            node_exec.return_value.issue_cmd.return_value = "volume-snap-s3.img 268435456 256573440\n"
            crd = replica_crd.CRD()
            with mock.patch.object(crd, "get", return_value=replicas):
                crd.log_image_file_sizes("vol-0")
        commands = [c.args[0] for c in node_exec.return_value.issue_cmd.call_args_list]
        self.assertEqual(2, len(commands))
        self.assertIn("/var/lib/longhorn/replicas/vol-0-aaaa/", commands[0])
        self.assertIn("/var/lib/longhorn/replicas/vol-0-bbbb/", commands[1])
        for command in commands:
            self.assertIn("stat -c '%n %s %b %B'", command)
        logged = " ".join(str(c.args[0]) for c in log.call_args_list)
        self.assertIn("r-a on linux-2", logged)
        self.assertIn("volume-snap-s3.img 268435456 256573440", logged)


if __name__ == "__main__":
    unittest.main()
