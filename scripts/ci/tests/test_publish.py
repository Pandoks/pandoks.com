import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
PINS = "k3s/components/images/kustomization.yaml"
CHARTS = ("postgres", "valkey", "clickhouse")


class PublishTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.work = Path(self.temp.name)
        self.repo = self.work / "source"
        self.repo.mkdir()
        self.git("init", "-b", "main")
        self.git("config", "user.name", "test")
        self.git("config", "user.email", "test@example.test")
        for name in [
            PINS,
            *(f"packages/{chart}/chart/Chart.yaml" for chart in CHARTS),
            *(f"apps/example/kube/{chart}.yaml" for chart in CHARTS),
        ]:
            target = self.repo / name
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(ROOT / name, target)
        (self.repo / "application.txt").write_text("full source snapshot\n")
        (self.repo / "apps/second.yaml").write_text(
            'kind: HelmChart\nspec:\n  chart: "oci://ghcr.io/pandoks/charts/valkey"\n  version: 0.1.0\n'
        )
        self.git("add", ".")
        self.git("commit", "-m", "source")
        self.source = self.git("rev-parse", "HEAD")
        self.remote = self.work / "origin.git"
        self.git("init", "--bare", str(self.remote))
        self.git("remote", "add", "origin", str(self.remote))
        self.git("push", "origin", "main")

        self.artifacts = self.work / "artifacts"
        self.artifacts.mkdir()
        names = subprocess.check_output(
            ["yq", ".images[].name", PINS], cwd=self.repo, text=True
        ).splitlines()
        self.images = [name.rsplit("/", 1)[1] for name in names]
        for image in self.images:
            (self.artifacts / f"{image}.txt").write_text(
                f"ghcr.io/pandoks/{image}@sha256:{'a' * 64}\n"
            )
        for chart in CHARTS:
            (self.artifacts / f"{chart}.version").write_text("0.0.0-ci.123.1\n")
        self.env = dict(
            os.environ,
            GITHUB_SHA=self.source,
            GITHUB_RUN_ID="123",
            GITHUB_RUN_ATTEMPT="1",
            GITHUB_OUTPUT=str(self.work / "output"),
            GITHUB_STEP_SUMMARY=str(self.work / "summary"),
        )

    def git(self, *args):
        return subprocess.check_output(
            ["git", *args], cwd=self.repo, text=True, stderr=subprocess.DEVNULL
        ).strip()

    def publish(self, previous="", images=None, charts=None, success=True):
        images = " ".join(self.images) if images is None else images
        charts = " ".join(CHARTS) if charts is None else charts
        result = subprocess.run(
            [str(ROOT / "scripts/ci/publish.sh"), str(self.artifacts), images, charts, previous],
            cwd=self.repo,
            env=self.env,
            check=False,
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode == 0, success, result.stdout + result.stderr)
        return result

    def release(self):
        return self.git("ls-remote", "origin", "refs/heads/deploy/production").split()[0]

    def test_release_contains_complete_source_and_pins(self):
        self.publish()
        release = self.release()
        self.assertEqual((self.work / "output").read_text(), f"revision={release}\n")
        self.assertEqual(self.git("show", f"{release}:SOURCE_REVISION"), self.source)
        self.assertEqual(self.git("show", f"{release}:application.txt"), "full source snapshot")
        self.assertIn("0.0.0-ci.123.1", self.git("show", f"{release}:apps/second.yaml"))
        pins = self.git("show", f"{release}:{PINS}")
        self.assertEqual(pins.count("sha256:" + "a" * 64), len(self.images))
        for chart in CHARTS:
            self.assertIn(
                "0.0.0-ci.123.1", self.git("show", f"{release}:apps/example/kube/{chart}.yaml")
            )
        self.assertEqual(self.git("rev-parse", "HEAD"), self.source)

    def test_partial_rerun_pins_each_published_chart_attempt(self):
        self.env["GITHUB_RUN_ATTEMPT"] = "2"
        (self.artifacts / "valkey.version").write_text("0.0.0-ci.123.2\n")
        self.publish()
        release = self.release()
        for chart in CHARTS:
            version = "0.0.0-ci.123.2" if chart == "valkey" else "0.0.0-ci.123.1"
            self.assertIn(
                f"version: {version}", self.git("show", f"{release}:apps/example/kube/{chart}.yaml")
            )

    def test_manifest_only_release_keeps_pins_and_extends_history(self):
        self.publish()
        first = self.release()
        self.git("reset", "--hard", self.source)
        shutil.rmtree(self.artifacts)
        (self.repo / "k3s/change.yaml").write_text("kind: ConfigMap\n")
        self.git("add", "k3s/change.yaml")
        self.git("commit", "-m", "manifest only")
        self.git("push", "origin", "main")
        self.env["GITHUB_SHA"] = self.git("rev-parse", "HEAD")
        self.env["GITHUB_RUN_ID"] = "124"
        self.publish(previous=first, images="", charts="")
        release = self.release()
        self.assertEqual(self.git("rev-parse", f"{release}^"), first)
        self.assertEqual(
            self.git("diff", "--name-only", first, release), "SOURCE_REVISION\nk3s/change.yaml"
        )

    def test_stale_main_never_publishes(self):
        self.publish()
        first = self.release()
        self.git("reset", "--hard", self.source)
        self.git("commit", "--allow-empty", "-m", "new main")
        self.git("push", "origin", "main")
        self.assertIn("newer main", self.publish(previous=first).stdout)
        self.assertEqual(first, self.release())
        self.assertEqual((self.work / "output").read_text(), f"revision={first}\n")

    def test_release_changed_since_detection_is_never_overwritten(self):
        self.publish()
        first = self.release()
        (self.artifacts / "valkey.txt").write_text(f"ghcr.io/pandoks/valkey@sha256:{'b' * 64}\n")
        self.publish(previous=first, images="valkey", charts="")
        second = self.release()
        self.publish(previous=first, images="", charts="", success=False)
        self.assertEqual(second, self.release())

    def test_release_deleted_since_detection_is_not_recreated(self):
        self.publish()
        first = self.release()
        self.git("push", "origin", "--delete", "deploy/production")
        self.publish(previous=first, images="", charts="", success=False)
        self.assertEqual(self.git("ls-remote", "origin", "refs/heads/deploy/production"), "")

    def test_missing_manifest_names_the_unpinned_chart(self):
        self.git("rm", "apps/example/kube/postgres.yaml")
        result = self.publish(success=False)
        self.assertIn("oci://ghcr.io/pandoks/charts/postgres", result.stderr)

    def test_bad_or_incomplete_artifacts_cannot_advance_a_release(self):
        self.publish()
        first = self.release()
        cases = [
            ("patroni.txt", None),
            ("patroni.txt", "ghcr.io/pandoks/patroni@sha256:bad\n"),
            ("patroni.txt", f"ghcr.io/pandoks/valkey@sha256:{'b' * 64}\n"),
            ("postgres.version", None),
            ("postgres.version", "0.0.0-ci.122.1\n"),
            ("postgres.version", "0.0.0-ci.123.0\n"),
            ("postgres.version", "0.0.0-ci.123.invalid\n"),
            ("postgres.version", "0.0.0-ci.123.2\n"),
        ]
        for name, value in cases:
            with self.subTest(name=name, value=value):
                path = self.artifacts / name
                original = path.read_text()
                if value is None:
                    path.unlink()
                else:
                    path.write_text(value)
                self.publish(previous=first, success=False)
                self.assertEqual(first, self.release())
                path.write_text(original)

    def test_unbuilt_images_and_charts_keep_the_previous_release_pins(self):
        self.publish(success=False, images="valkey", charts="valkey")
        self.publish()
        first = self.release()
        self.git("reset", "--hard", self.source)
        for artifact in self.artifacts.iterdir():
            artifact.unlink()
        (self.artifacts / "valkey.txt").write_text(f"ghcr.io/pandoks/valkey@sha256:{'b' * 64}\n")
        (self.artifacts / "valkey.version").write_text("0.0.0-ci.124.1\n")
        self.env["GITHUB_RUN_ID"] = "124"
        self.publish(previous=first, images="valkey", charts="valkey")
        release = self.release()
        pins = self.git("show", f"{release}:{PINS}")
        self.assertEqual(pins.count("sha256:" + "a" * 64), len(self.images) - 1)
        self.assertIn("sha256:" + "b" * 64, pins)
        for chart in CHARTS:
            version = "0.0.0-ci.124.1" if chart == "valkey" else "0.0.0-ci.123.1"
            for path in [f"apps/example/kube/{chart}.yaml", f"packages/{chart}/chart/Chart.yaml"]:
                self.assertIn(f"version: {version}", self.git("show", f"{release}:{path}"))


if __name__ == "__main__":
    unittest.main()
