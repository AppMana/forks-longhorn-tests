import unittest

from robot.api import TestSuite

from exclude_tests import ExcludeTests


def suite_tree():
    root = TestSuite(name="Tests")
    backup = root.suites.create(name="Test Backup")
    for name in ("Test Backup Volume", "Test Backupstore With Existing Backups", "Test Incremental Restore"):
        backup.tests.create(name=name)
    root.suites.create(name="Test Snapshot").tests.create(name="Test Backupstore With Existing Backups Later")
    return root


def names(suite):
    return [test.name for test in suite.all_tests]


class ExcludeTestsTest(unittest.TestCase):
    def test_removes_only_the_exactly_named_test(self):
        root = suite_tree()
        root.visit(ExcludeTests("Test Backupstore With Existing Backups"))
        self.assertEqual(
            ["Test Backup Volume", "Test Incremental Restore", "Test Backupstore With Existing Backups Later"],
            names(root),
        )

    def test_a_name_that_matches_nothing_becomes_a_failing_test(self):
        root = suite_tree()
        root.visit(ExcludeTests("Test That Was Renamed"))
        failing = [t for t in root.all_tests if t.name.startswith("Excluded test not found")]
        self.assertEqual(1, len(failing))
        self.assertIn("Test That Was Renamed", failing[0].name)
        self.assertEqual("Fail", failing[0].body[0].name)
        self.assertEqual(4 + 1, len(names(root)))


if __name__ == "__main__":
    unittest.main()
