#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
# SPDX-License-Identifier: Apache-2.0

"""Test OCI artifact adoption and publication with local fixtures.

Guard against conflicting versions, unsafe retries, and partial adoption.
"""

import importlib.util
import io
import json
import os
import subprocess
import sys
import tarfile
import tempfile
from contextlib import chdir
import unittest
from pathlib import Path
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("artifacts", ROOT / "hack/ci-component-artifacts.py")
artifacts = importlib.util.module_from_spec(spec)
spec.loader.exec_module(artifacts)


class PublicationTests(unittest.TestCase):
    def test_unregistered_component_rejected_at_artifact_cli(self):
        for action, argument in (("capture", []), ("publish", ["digests"])):
            with self.subTest(action=action):
                result = subprocess.run([sys.executable, ROOT / "hack/ci-component-artifacts.py", action,
                                         "unregistered-operator", "0.1.0", "a" * 40, *argument],
                                        cwd=ROOT, capture_output=True, text=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Unregistered component: unregistered-operator", result.stderr)

    def test_rebuilt_chart_bytes(self):
        with tempfile.TemporaryDirectory() as tmp:
            archives = []
            for i, order in enumerate([["Chart.yaml", "values.yaml"], ["values.yaml", "Chart.yaml"]]):
                path = Path(tmp) / f"{i}.tgz"
                with tarfile.open(path, "w:gz") as archive:
                    for name in order:
                        contents = name.encode()
                        member = tarfile.TarInfo("component/" + name)
                        member.mtime, member.size = 12345 + i, len(contents)
                        archive.addfile(member, io.BytesIO(contents))
                archives.append(artifacts.canonical_archive(path))
            self.assertEqual(*archives)

    def test_timeout_after_accepted_put_inspects_existing_bytes(self):
        manifest = {"mediaType": artifacts.MANIFEST, "layers": []}
        digest = artifacts.descriptor(artifacts.MANIFEST, artifacts.encode(manifest))["digest"]
        with patch.object(artifacts, "head", side_effect=[None, digest]), \
                patch.object(artifacts.time, "sleep"), patch.object(artifacts, "command") as put:
            put.side_effect = subprocess.CalledProcessError(1, "regctl")
            self.assertEqual(artifacts.push_manifest("example.invalid/charts/c", "1.2.3", manifest),
                             "example.invalid/charts/c@" + digest)
            self.assertEqual(put.call_count, 1)

    def test_conflicting_version_never_writes(self):
        with patch.object(artifacts, "head", return_value="sha256:" + "a" * 64), \
                patch.object(artifacts, "command") as put, self.assertRaisesRegex(ValueError, "Immutable tag"):
            artifacts.push_manifest("example.invalid/operator", "1.2.3", {"mediaType": artifacts.INDEX})
        put.assert_not_called()

    def test_unavailable_registry_fails_closed(self):
        denied = subprocess.CompletedProcess([], 1, stdout=b"", stderr=b"unauthorized: HTTP 401")
        with patch.object(artifacts.subprocess, "run", return_value=denied), self.assertRaisesRegex(RuntimeError, "401"):
            artifacts.head("example.invalid/operator:1.2.3")

    def test_cutover_refuses_newer_legacy_tag(self):
        with patch.object(artifacts, "command", return_value=b'["0.9.0","0.10.0","latest"]'), \
                self.assertRaisesRegex(ValueError, "latest"):
            artifacts.capture("c5c3-operator", "0.9.0", "a" * 40)

    def test_cutover_refuses_invalid_signer_commit(self):
        with patch.object(artifacts, "head", return_value="sha256:" + "a" * 64), \
                patch.object(artifacts, "command", side_effect=[b'["1.2.3"]', subprocess.CalledProcessError(1, "cosign")]) as cmd, \
                self.assertRaises(subprocess.CalledProcessError):
            artifacts.capture("target-cluster-access", "1.2.3", "b" * 40)
        self.assertIn("b" * 40, cmd.call_args.args)
        self.assertIn(artifacts.LEGACY_SIGNER, cmd.call_args.args)

    def test_atomic_adoption_in_disposable_git_remote(self):
        pins = json.loads((ROOT / "releases/component-adoption.json").read_text())
        with tempfile.TemporaryDirectory() as tmp, chdir(tmp), patch.dict(os.environ, {
            "GIT_ALLOW_PROTOCOL": "file", "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
        }):
            run = artifacts.command
            run("git", "init", "-q", "-b", "main")
            run("git", "config", "user.name", "Release fixture")
            run("git", "config", "user.email", "fixture@example.invalid")
            run("git", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture")
            run("git", "init", "-q", "--bare", "remote.git")
            run("git", "remote", "add", "origin", str(Path("remote.git").resolve()))
            revision = run("git", "rev-parse", "HEAD").decode().strip()
            for pin in pins.values():
                for kind in ("chart", "image"):
                    if kind in pin:
                        pin[kind]["revision"] = revision
            path = Path("adoption.json")
            path.write_text(json.dumps({**pins, "retired-operator": pins["barbican-operator"]}))

            def local_command(*args):
                if args[0] == "node":
                    return json.dumps([*pins, "new-operator"]).encode()
                self.assertEqual(args[0], "git")
                return run(*args)

            def capture(name, version, source):
                self.assertEqual(source, revision)
                self.assertEqual(version, pins[name]["version"])
                return pins[name]

            with patch.object(artifacts, "command", side_effect=local_command), \
                    patch.object(artifacts, "capture", return_value={}), self.assertRaisesRegex(ValueError, "differ"):
                artifacts.adopt(path)
            self.assertEqual(run("git", "--git-dir", "remote.git", "tag"), b"")
            with patch.object(artifacts, "command", side_effect=local_command), \
                    patch.object(artifacts, "capture", side_effect=capture) as inspect:
                artifacts.adopt(path)
                artifacts.adopt(path)
                self.assertEqual(inspect.call_count, len(pins))
            tags = run("git", "--git-dir", "remote.git", "tag").decode().splitlines()
            self.assertEqual(sorted(tags), sorted(name + "-v" + pin["version"] for name, pin in pins.items()))

    def test_component_sources_and_shapes(self):
        pins = json.loads((ROOT / "releases/component-adoption.json").read_text())
        for name, pin in pins.items():
            kinds = ["chart"] if name == "target-cluster-access" else ["chart", "image"]
            self.assertEqual(set(pin), {"version", *kinds})
            for kind in kinds:
                self.assertRegex(pin[kind]["revision"], r"^[a-f0-9]{40}$")
                self.assertRegex(pin[kind]["digest"], "^" + artifacts.DIGEST + "$")
                prefix = "ghcr.io/c5c3/" + ("charts/" if kind == "chart" else "")
                self.assertEqual(pin[kind]["repository"], prefix + name)


if __name__ == "__main__":
    unittest.main()
