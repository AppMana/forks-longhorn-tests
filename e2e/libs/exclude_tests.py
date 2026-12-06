"""Robot pre-run modifier that removes tests by exact name.

Usage: robot --prerunmodifier "exclude_tests.ExcludeTests:<test name>[:<test name>...]"

Tag exclusion would also drop unrelated tests that share a tag. A name that no
longer matches any test is reported as a failing test instead of being ignored.
"""
from robot.api import SuiteVisitor


class ExcludeTests(SuiteVisitor):
    def __init__(self, *names):
        self.names = set(names)
        self.found = set()

    def start_suite(self, suite):
        kept = [test for test in suite.tests if test.name not in self.names]
        self.found.update(test.name for test in suite.tests if test.name in self.names)
        suite.tests = kept

    def end_suite(self, suite):
        if suite.parent is not None:
            return
        for name in sorted(self.names - self.found):
            test = suite.tests.create(name=f"Excluded test not found: {name}")
            test.body.create_keyword("Fail", args=[f"--prerunmodifier excludes '{name}', which matches no test"])

    def visit_test(self, test):
        pass
