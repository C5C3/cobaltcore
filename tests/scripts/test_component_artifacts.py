#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
# SPDX-License-Identifier: Apache-2.0

"""Test immutable component publication and retries with local fixtures."""

import importlib.util
import io
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("artifacts", ROOT / "hack/ci-component-artifacts.py")
artifacts = importlib.util.module_from_spec(spec)
spec.loader.exec_module(artifacts)


class PublicationTests(unittest.TestCase):
    def test_unregistered_component_rejected_at_artifact_cli(self):
        result = subprocess.run([sys.executable, ROOT / "hack/ci-component-artifacts.py", "publish",
                                 "unregistered-operator", "0.1.0", "a" * 40, "digests"],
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


if __name__ == "__main__":
    unittest.main()
