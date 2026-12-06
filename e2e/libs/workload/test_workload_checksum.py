import unittest
from unittest import mock

from workload import workload


class WorkloadPodDataChecksumTest(unittest.TestCase):
    def setUp(self):
        patches = [
            mock.patch.object(workload, "get_retry_count_and_interval", return_value=(2, 0)),
            mock.patch.object(workload, "get_workload_pod_names", return_value=["windows-ntfs-0"]),
            mock.patch.object(workload, "wait_for_pod_status"),
            mock.patch.object(workload, "_pod_is_windows", return_value=True),
            mock.patch.object(workload.client, "CoreV1Api"),
        ]
        for p in patches:
            p.start()
            self.addCleanup(p.stop)

    def test_windows_powershell_line_ending_matches_written_checksum(self):
        with mock.patch.object(workload, "stream", return_value="5ec80ec858a96eb2a7ccd5796f432ab0\r\n"):
            workload.check_workload_pod_data_checksum(
                "5ec80ec858a96eb2a7ccd5796f432ab0", "windows-ntfs", "data.bin")

    def test_windows_checksum_mismatch_still_fails(self):
        with mock.patch.object(workload, "stream", return_value="00000000000000000000000000000000\r\n"):
            with self.assertRaises(AssertionError):
                workload.check_workload_pod_data_checksum(
                    "5ec80ec858a96eb2a7ccd5796f432ab0", "windows-ntfs", "data.bin")

    def test_get_windows_checksum_has_no_line_ending(self):
        with mock.patch.object(workload, "stream", return_value="5ec80ec858a96eb2a7ccd5796f432ab0\r\n"):
            self.assertEqual(
                "5ec80ec858a96eb2a7ccd5796f432ab0",
                workload.get_workload_pod_data_checksum("windows-ntfs", "data.bin"))


if __name__ == "__main__":
    unittest.main()
