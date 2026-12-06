import importlib.util
import re
import tempfile
from pathlib import Path
import subprocess
import unittest
from unittest.mock import patch

import yaml

spec = importlib.util.spec_from_file_location("pipeline_db_tests", Path(__file__).with_name("pipeline-db-tests.py"))
runner = importlib.util.module_from_spec(spec)
spec.loader.exec_module(runner)


class DatabaseBudgets(unittest.TestCase):
    def setUp(self):
        self.budgets = yaml.safe_load(runner.BUDGETS_PATH.read_text())
        self.classes = runner.read_classes(self.budgets)
        self.parallelism = runner.read_parallelism(self.budgets)
        self.dsn = "postgres://memql:test@localhost:5432/memql?sslmode=disable"
        self.environment = patch.dict(runner.os.environ, MEMQL_DATABASE_DSN=self.dsn, MEMQL_REQUIRE_DB="1")
        self.environment.start()
        self.addCleanup(self.environment.stop)

    def test_native_entrypoint_runs_without_a_workflow_directory(self):
        with tempfile.TemporaryDirectory() as directory:
            budgets = Path(directory) / "db-test-budgets.yaml"
            budgets.write_text(yaml.safe_dump(self.budgets))
            self.assertFalse((Path(directory) / ".github").exists())
            with patch.object(runner, "BUDGETS_PATH", budgets), patch.dict(runner.os.environ, MEMQL_PACKAGES="./component/memql"), patch.object(runner, "run", return_value=7) as execute:
                self.assertEqual(runner.main(), 7)
                execute.assert_called_once_with(["./component/memql"], self.classes, self.parallelism)

    def test_real_table_preserves_every_selected_package_and_budget(self):
        packages = ["component/memql", "component/packages", "integrations/work", "integrations/library", "integrations/release", "integrations/installation", "component/campaigns", "component/emailstats", "integrations/shopify", "component/datasync", "packs/wholesalepack", "component/storestats", "integrations/calls", "component/pipelinerun", "component/memql/sense"]
        selected = [runner.MODULE + p for p in packages]
        commands = runner.commands(selected, self.classes, self.parallelism)
        self.assertCountEqual([p for _, command in commands for p in command[6:]], selected)
        by_class = dict(commands)
        for name, timeout in [("memql", "1800s"), ("packages", "900s"), ("work", "480s"), ("library", "300s"), ("release", "600s"), ("installation", "1200s"), ("campaigns", "1200s"), ("emailstats", "300s"), ("shopify", "600s"), ("datasync", "300s"), ("wholesale", "1200s"), ("storestats", "1140s"), ("calls", "2700s"), ("default", "180s")]:
            self.assertEqual(by_class[name][:6], ["go", "test", "-count=1", "-p=1", "-parallel=4", "-timeout=" + timeout])

    def test_db_step_timeout_outlasts_the_largest_class_and_its_shard_setup(self):
        # A shard spends minutes before its packages run (555s on main's
        # a734eb107 run, before integrations/calls began), and smaller packages
        # share it. A class that leaves the step less than 15 minutes of that
        # lets the step's deadline end the shard before the package alarm names
        # the test it was running, so a raised class raises the step with it.
        manifest = yaml.safe_load((Path(__file__).resolve().parents[2] / "memql-package.yaml").read_text())
        steps = [step for stage in manifest["pipeline"]["stages"] for step in stage.get("steps", []) if step.get("name") == "db-tests"]
        self.assertEqual(len(steps), 1)
        duration = re.fullmatch(r"(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?", steps[0]["timeout"])
        self.assertIsNotNone(duration, steps[0]["timeout"])
        step_seconds = sum(int(value or 0) * scale for value, scale in zip(duration.groups(), (3600, 60, 1)))
        largest = max(int(timeout[:-1]) for _, _, timeout in self.classes)
        self.assertGreaterEqual(step_seconds - largest, 900, "db-tests timeout %s leaves %ds beside the %ds class" % (steps[0]["timeout"], step_seconds - largest, largest))

    def test_shared_parallelism_is_bounded_and_not_inherited_from_cpu_count(self):
        for value in ("0", "33", "-1", "4 -run=None", "", None):
            with self.subTest(value=value), self.assertRaises(ValueError):
                self.budgets["databaseParallelism"] = value
                runner.read_parallelism(self.budgets)
        for value in ("1", "4", "32"):
            self.budgets["databaseParallelism"] = value
            self.assertEqual(runner.read_parallelism(self.budgets), int(value))

    def test_test_failure_stops_without_retry_or_false_success(self):
        with patch.object(runner, "sql") as sql, patch.object(runner.subprocess, "run", return_value=subprocess.CompletedProcess([], 7)) as execute:
            self.assertEqual(runner.run(["./component/memql", "./component/pipelinerun"], self.classes, self.parallelism), 7)
            self.assertEqual(execute.call_count, 1)
            self.assertTrue(sql.call_args_list[-1].args[1].startswith("DROP DATABASE memql_pipeline_"))

    def test_classes_receive_distinct_databases_without_changing_selected_tests(self):
        with patch.object(runner, "sql") as sql, patch.object(runner.subprocess, "run", return_value=subprocess.CompletedProcess([], 0)) as execute:
            selected = ["./component/memql", "./integrations/library", "./component/pipelinerun"]
            self.assertEqual(runner.run(selected, self.classes, self.parallelism), 0)
            calls = execute.call_args_list
            self.assertEqual([call.args[0] for call in calls], [command for _, command in runner.commands(selected, self.classes, self.parallelism)])
            databases = [call.kwargs["env"]["MEMQL_DATABASE_DSN"] for call in calls]
            self.assertEqual(len(set(databases)), 3)
            self.assertNotIn(self.dsn, databases)
            for call, dsn in zip(calls, databases):
                self.assertEqual(call.kwargs["env"]["MEMQL_REQUIRE_DB"], "1")
                self.assertTrue(dsn.startswith("postgres://memql:test@localhost:5432/memql_pipeline_"))
                self.assertTrue(dsn.endswith("?sslmode=disable"))
            creates = [call.args[1].removeprefix("CREATE DATABASE ") for call in sql.call_args_list if call.args[1].startswith("CREATE DATABASE ")]
            drops = [call.args[1].removeprefix("DROP DATABASE ").removesuffix(" WITH (FORCE)") for call in sql.call_args_list if call.args[1].startswith("DROP DATABASE ")]
            self.assertEqual(creates, drops)

    def test_failed_database_creation_never_drops_an_existing_database(self):
        with patch.object(runner, "sql", side_effect=OSError("create failed")) as sql, self.assertRaises(OSError):
            runner.run(["./integrations/library"], self.classes, self.parallelism)
        self.assertEqual(sql.call_count, 1)

    def test_failed_extension_setup_still_cleans_up_and_runs_no_tests(self):
        with patch.object(runner, "sql", side_effect=[None, OSError("extensions failed"), None]) as sql, patch.object(runner.subprocess, "run") as execute, self.assertRaises(OSError):
            runner.run(["./integrations/library"], self.classes, self.parallelism)
        execute.assert_not_called()
        self.assertTrue(sql.call_args_list[-1].args[1].startswith("DROP DATABASE memql_pipeline_"))

    def test_cleanup_failure_cannot_report_success(self):
        with patch.object(runner, "sql", side_effect=[None, None, OSError("drop failed")]), patch.object(runner.subprocess, "run", return_value=subprocess.CompletedProcess([], 0)), self.assertRaises(OSError):
            runner.run(["./integrations/library"], self.classes, self.parallelism)

    def test_nonlocal_or_ambiguous_service_uri_is_refused_before_effects(self):
        for dsn in ["", "postgres://remote/memql", "postgres://localhost/", "postgres://localhost/memql?host=remote", "postgres://localhost/memql?hostaddr=10.0.0.1", "postgres://localhost/memql?service=remote", "postgres://localhost/memql?host=", "host=localhost dbname=memql"]:
            with self.subTest(dsn=dsn), patch.dict(runner.os.environ, MEMQL_DATABASE_DSN=dsn), patch.object(runner, "sql") as sql, self.assertRaises(ValueError):
                runner.run(["./integrations/library"], self.classes, self.parallelism)
            sql.assert_not_called()

    def test_libpq_environment_cannot_redirect_the_loopback_uri(self):
        with patch.dict(runner.os.environ, PGHOSTADDR="10.0.0.1", PGSERVICE="remote", PGPORT="9999"), patch.object(runner.subprocess, "run") as execute:
            runner.sql(self.dsn, "SELECT 1")
        call = execute.call_args
        self.assertNotIn(self.dsn, call.args[0])
        self.assertTrue(call.kwargs["check"])
        self.assertEqual(call.kwargs["timeout"], 45)
        env = call.kwargs["env"]
        self.assertEqual(env["PGDATABASE"], "memql")
        self.assertEqual(env["PGHOST"], "localhost")
        self.assertEqual(env["PGPORT"], "5432")
        self.assertEqual(env["PGUSER"], "memql")
        self.assertEqual(env["PGPASSWORD"], "test")
        self.assertEqual(env["PGOPTIONS"], "-c statement_timeout=30000")
        for key in ("PGHOSTADDR", "PGSERVICE", "PGSERVICEFILE"):
            self.assertNotIn(key, env)

    def test_refuses_empty_duplicate_or_expanding_selection(self):
        for packages in [[], ["./a", "./a"], ["./..."], ["-run=TestOne"], ["./a/../b"], ["foreign/module"]]:
            with self.subTest(packages=packages), self.assertRaises(ValueError):
                runner.commands(packages, self.classes, self.parallelism)

    def test_db_cannot_silently_skip(self):
        with patch.dict(runner.os.environ, {}, clear=True), self.assertRaises(ValueError):
            runner.main()


if __name__ == "__main__":
    unittest.main()
