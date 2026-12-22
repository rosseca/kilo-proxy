"""Offline release selection, resource isolation and mandatory acceptance tests."""

import hashlib
import io
import json
from pathlib import Path
import stat
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch
import zipfile

import check_t3_compatibility as t3


STABLE = "v0.1.17"
NIGHTLY = "v0.1.18-nightly.20261222.6614"


def fixture(tag=STABLE):
    names = [f"T3-Code-{tag[1:]}-{suffix}" for suffix in ("arm64.zip", "amd64.deb")]
    return {"tag_name": tag, "prerelease": tag == NIGHTLY, "draft": False,
            "published_at": "2026-12-19T03:06:50Z",
            "assets": [{"name": name, "state": "uploaded", "size": 3,
                        "digest": "sha256:" + hashlib.sha256(b"abc").hexdigest(),
                        "browser_download_url": f"{t3.DOWNLOADS}/{tag}/{name}"}
                       for name in names]}


class SelectionTests(unittest.TestCase):
    def test_channels_and_pins(self):
        stable, nightly = fixture(), fixture(NIGHTLY)
        with patch.object(t3, "download", return_value=stable) as get:
            self.assertEqual(stable, t3.fetch_release("stable", ""))
            self.assertEqual(get.call_args.args[0], f"{t3.RELEASES}/latest")
        with patch.object(t3, "download", return_value=[stable, dict(nightly, draft=True), nightly]):
            self.assertEqual(nightly, t3.fetch_release("nightly", ""))
        with patch.object(t3, "download", return_value=[stable]):
            with self.assertRaises(ValueError):
                t3.fetch_release("nightly", "")
        with patch.object(t3, "download", return_value=nightly) as get:
            for tag in [STABLE, "../latest", NIGHTLY + "/file", NIGHTLY + "..3"]:
                with self.assertRaises(ValueError):
                    t3.fetch_release("nightly", tag)
            get.assert_not_called()
            self.assertEqual(nightly, t3.fetch_release("nightly", NIGHTLY))
            self.assertEqual(get.call_args.args[0], f"{t3.RELEASES}/tags/{NIGHTLY}")

    def test_asset_is_unique_and_matches_release(self):
        for tag, channel in [(STABLE, "stable"), (NIGHTLY, "nightly")]:
            release = fixture(tag)
            for platform, index in [("darwin", 0), ("linux", 1)]:
                self.assertEqual(t3.select_asset(release, channel, tag, platform),
                                 release["assets"][index])
        stable = fixture()
        for bad in [fixture(NIGHTLY), dict(stable, draft=True), dict(stable, prerelease=True),
                    dict(stable, assets=[]), dict(stable, assets=stable["assets"] * 2)]:
            with self.assertRaises(ValueError):
                t3.select_asset(bad, "stable", "", "darwin")
        with self.assertRaises(ValueError):
            t3.select_asset(stable, "stable", "v0.1.16", "darwin")
        for field, value in [("state", "new"), ("size", -1), ("digest", None),
                             ("browser_download_url", "https://example.org/fake.zip")]:
            release = fixture()
            release["assets"][0][field] = value
            with self.assertRaises(ValueError):
                t3.select_asset(release, "stable", STABLE, "darwin")

    def test_verifies_bytes_before_parsing(self):
        with tempfile.TemporaryDirectory() as work:
            path = Path(work) / "download"
            asset = fixture()["assets"][0]
            path.write_bytes(b"abc")
            t3.verify_archive(path, asset)
            for content in [b"abcde", b"xyz"]:
                path.write_bytes(content)
                with self.assertRaises(ValueError):
                    t3.verify_archive(path, asset)

    @patch.object(t3.sys, "platform", "darwin")
    @patch.object(t3, "download", side_effect=AssertionError("unexpected network access"))
    @patch.object(t3, "extract_resources", side_effect=AssertionError("unverified archive"))
    def test_bad_local_replay_never_extracts_or_downloads(self, extract, download):
        with tempfile.TemporaryDirectory() as work:
            metadata = Path(work) / "release.json"
            metadata.write_text(json.dumps(fixture()), encoding="utf-8")
            archive = Path(work) / "archive.zip"
            archive.write_bytes(b"xyz")
            argv = ["check", "--channel", "stable", "--work-dir", work, "--tag", STABLE,
                    "--metadata", str(metadata), "--archive", str(archive)]
            with patch.object(t3.sys, "argv", argv), patch("builtins.print"):
                with self.assertRaisesRegex(ValueError, "SHA-256 mismatch"):
                    t3.main()
            extract.assert_not_called()
            download.assert_not_called()


class PackageTests(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.root = Path(work.name)
        self.path = self.root / "t3.zip"

    def test_zip_uses_only_static_resources(self):
        app = "T3 Code (Nightly).app"
        prefix = app + "/Contents/Resources/app.asar"
        asset = prefix + ".unpacked/apps/server/dist/client/assets/test.woff2"
        with zipfile.ZipFile(self.path, "w") as archive:
            archive.writestr(prefix, b"archive")
            archive.writestr(asset, b"font")
            archive.writestr(app + "/Contents/MacOS/t3code", b"binary")
            archive.writestr("../outside", b"ignored")
        package = t3.extract_resources(self.path, "darwin", self.root)
        self.assertEqual(package, self.root / app)
        self.assertEqual((self.root / asset).read_bytes(), b"font")
        self.assertFalse((package / "Contents" / "MacOS").exists())

    def test_zip_rejects_resource_links_and_traversal(self):
        prefix = "T3 Code.app/Contents/Resources/app.asar"
        link = zipfile.ZipInfo(prefix)
        link.external_attr = (stat.S_IFLNK | 0o777) << 16
        for name in [link, prefix + ".unpacked/apps/server/dist/client/../file"]:
            with zipfile.ZipFile(self.path, "w") as archive:
                archive.writestr(name, b"unsafe")
            with self.assertRaises(ValueError):
                t3.extract_resources(self.path, "darwin", self.root)

    def test_linux_reads_payload_without_installing(self):
        stream = io.BytesIO()
        with tarfile.open(fileobj=stream, mode="w") as archive:
            for name in ("./opt/T3 Code (Beta)/resources/app.asar", "./opt/T3 Code (Beta)/t3code"):
                member = tarfile.TarInfo(name)
                member.size = 3
                archive.addfile(member, io.BytesIO(b"abc"))
        stream.seek(0)
        with patch.object(t3.subprocess, "Popen") as run:
            proc = run.return_value.__enter__.return_value
            proc.stdout = stream
            proc.wait.return_value = 0
            package = t3.extract_resources(self.path, "linux", self.root)
        self.assertEqual(package, self.root / "opt" / "T3 Code (Beta)" / "t3code")
        self.assertFalse(package.exists())
        self.assertEqual((package.parent / "resources" / "app.asar").read_bytes(), b"abc")

    @patch.object(t3.subprocess, "check_output", return_value=b"{}")
    @patch.object(t3.subprocess, "run")
    def test_missing_or_skipped_go_tests_fail(self, run, _):
        for action in ["skip", None, "skipped-subtest", "pass"]:
            events = [{"Action": "pass", "Test": name} for name in t3.TESTS[:-1]]
            if action == "skipped-subtest":
                events.append({"Action": "pass", "Test": t3.TESTS[-1]})
                events.append({"Action": "skip", "Test": t3.TESTS[1] + "/opencode"})
            elif action:
                events.append({"Action": action, "Test": t3.TESTS[-1]})
            stdout = "\n".join(map(json.dumps, events))
            run.return_value = subprocess.CompletedProcess([], 0, stdout)
            args = (self.path, self.root / "release.json", "stable", "0.1.17", self.root)
            if action == "pass":
                t3.check_contract(*args)
            else:
                with self.assertRaises(RuntimeError):
                    t3.check_contract(*args)
        env = run.call_args.kwargs["env"]
        self.assertEqual(env["KILO_TEST_T3_VERSION"], "0.1.17")
        self.assertEqual(env["KILO_TEST_T3_CHANNEL"], "stable")
        self.assertEqual(env["KILO_TEST_T3_RUNTIME_APP"], str(self.path))
        self.assertEqual(env["KILO_TEST_T3_METADATA"], str(self.root / "release.json"))
        self.assertNotIn("KILO_TEST_T3_RUNTIME_OUTPUT", env)


if __name__ == "__main__":
    unittest.main()
