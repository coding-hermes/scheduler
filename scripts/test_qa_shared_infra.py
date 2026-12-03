import concurrent.futures
import importlib.util
import json
import tempfile
import unittest
from pathlib import Path

spec = importlib.util.spec_from_file_location("qa_shared_infra", Path(__file__).with_name("qa_shared_infra.py"))
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)


class SharedInfraTests(unittest.TestCase):
    def test_concurrent_projects_share_one_row(self):
        with tempfile.TemporaryDirectory() as d:
            board = Path(d) / "board" / "tasks.jsonl"
            def file(i):
                return mod.append(board, {"scope": "fleet-infra", "incident_key": "bunker-capacity", "resource": "server-1", "title": "Capacity exhausted", "project": str(i), "evidence": "spawn failure"})
            with concurrent.futures.ThreadPoolExecutor(max_workers=12) as pool:
                results = list(pool.map(file, range(40)))
            self.assertEqual(sum(created for _, created in results), 1)
            self.assertEqual(len({identifier for identifier, _ in results}), 1)
            self.assertEqual(len(board.read_text().splitlines()), 1)
            other = {"scope": "fleet-infra", "incident_key": "bunker-capacity", "resource": "server-2", "title": "Capacity exhausted", "project": "test", "evidence": "failure"}
            self.assertTrue(mod.append(board, other)[1])
            self.assertEqual(len(board.read_text().splitlines()), 2)

    def test_fail_closed_on_local_or_corrupt_board(self):
        with tempfile.TemporaryDirectory() as d:
            board = Path(d) / "tasks.jsonl"
            finding = {"scope": "project-local", "incident_key": "x", "resource": "y", "title": "t", "project": "p", "evidence": "e"}
            with self.assertRaises(ValueError):
                mod.append(board, finding)
            finding["scope"] = "fleet-infra"
            board.write_text("broken\n")
            with self.assertRaises(ValueError):
                mod.append(board, finding)
            self.assertEqual(board.read_text(), "broken\n")


if __name__ == "__main__":
    unittest.main()
