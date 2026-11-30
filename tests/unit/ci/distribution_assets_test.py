# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
# SPDX-License-Identifier: Apache-2.0

"""Test candidate assembly, stable promotion, and pin updates with read-only fixtures.

Check asset reuse on promotion and rejection of drift or untrusted artifacts.
"""

import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
SCRIPT = ROOT / "hack/ci-distribution-assets.py"
RC = "0.9.0-rc.2"
COMMIT = "a" * 40
CATALOG = Path(".github/actions/semantic-release/components.json")

# Each mock below implements only the exact read commands assembly is allowed.
REGISTRY = '''#!/usr/bin/env python3
import json, os, re, sys
from pathlib import Path
cmd, *args = sys.argv
pins = json.loads(Path("registry.json").read_text())
if cmd.endswith("crane"):
    verb, ref = args
    if verb == "digest":
        print(pins[ref]["digest"])
    elif verb == "manifest":
        p = pins[ref]
        print(json.dumps({"annotations":{"org.opencontainers.image.revision":p["revision"]},
            "config":{"mediaType":"application/vnd.cncf.helm.config.v1+json","digest":p["config"]},
            "layers":[{"mediaType":"application/vnd.cncf.helm.chart.content.v1.tar+gzip"}]}))
    elif verb == "blob":
        print(json.dumps(pins[ref]))
    else: sys.exit(9)
elif cmd.endswith("cosign"):
    p = pins[args[-1]]
    assert args[0] == "verify" and args[args.index("--certificate-oidc-issuer")+1] == "https://token.actions.githubusercontent.com"
    assert args[args.index("--certificate-github-workflow-sha")+1] == p["revision"]
    assert re.fullmatch(args[args.index("--certificate-identity-regexp")+1], p["signer"])
elif cmd.endswith("git"):
    if args[:2] == ["tag","--list"]: print("v0.9.0-rc.1\\nv0.9.0-rc.2")
    elif args == ["tag", "--merged", "HEAD", "--sort=-version:refname", "--list", "keystone-operator-v*"]:
        print("keystone-operator-v9.0.0-rc.1\\nkeystone-operator-v8.1.2")
    elif args == ["rev-parse", "--verify", "refs/tags/keystone-operator-v8.1.2^{commit}"]: print(os.environ.get("COMPONENT_SOURCE",os.environ["GITHUB_SHA"]))
    elif args == ["rev-parse","v0.9.0-rc.2^{commit}"]: print(os.environ["RC_SOURCE"])
    else: sys.exit(9)
elif cmd.endswith("gh"):
    if args == ["release","view","v0.9.0-rc.2","--json","isDraft,isPrerelease,assets"]:
        print(Path("release.json").read_text())
    elif args[:4] == ["release","download","v0.9.0-rc.2","--dir"]:
        from shutil import copyfile
        for path in Path("published").iterdir(): copyfile(path, Path(args[4])/path.name)
    else: sys.exit(9)
'''


def shasum(content):
    return "sha256:" + hashlib.sha256(content).hexdigest()


class Distribution(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.cwd = Path(self.temp.name)
        # Freeze the test series. A newly registered component may be waiting
        # for its first signed release before a maintainer can capture its pin.
        def write(path, content):
            path = self.cwd / path
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(content)

        names = ("barbican-operator", "keystone-operator", "target-cluster-access")
        legacy = json.loads((ROOT / "releases/component-adoption.json").read_bytes())
        components = {name: legacy[name] for name in names}
        upstream = json.loads((ROOT / "distribution/components.lock.json").read_bytes())["upstream"]
        self.pins = {"schemaVersion": 1, "components": components, "upstream": upstream}
        write("releases/component-adoption.json", json.dumps(components))
        self.catalog = self.cwd / CATALOG
        write(CATALOG, json.dumps({"defaultInitialVersion": "1.0.0", "components": {n: {} for n in names}}))
        for name, pin in components.items():
            chart = (Path("deploy/bases") / name if name == "target-cluster-access" else
                     Path("operators") / name.removesuffix("-operator") / "helm" / name)
            write(chart / "Chart.yaml", f"name: {name}\nversion: {pin['version']}\n")
        bases = Path("deploy/bases/operators")
        source = bases / "sources/openbao-operator.yaml"
        write(source, (ROOT / source).read_text())
        write(bases / "namespaces.yaml", json.dumps({"kind": "Namespace", "metadata": {"name": "test"}}))
        for name in ("barbican-operator", "keystone-operator", "openbao-operator"):
            write(bases / f"releases/{name}.yaml", json.dumps({
                "kind": "HelmRelease", "metadata": {"name": name, "namespace": "test"}, "spec": {},
            }))
        self.lock = self.cwd / "distribution/components.lock.json"
        write(self.lock, json.dumps(self.pins))
        self.registry = {}
        for name, p in (self.pins["components"] | self.pins["upstream"]).items():
            for kind, art in p.items():
                if kind == "version":
                    continue
                repo, version = art["repository"], p["version"]
                signer = "https://github.com/C5C3/cobaltcore/.github/workflows/ci.yaml@refs/heads/main"
                if name == "openbao-operator":
                    workflow = "release" if kind == "chart" else "reusable-build"
                    signer = f"https://github.com/kubebao/openbao-operator/.github/workflows/{workflow}.yml@refs/tags/{version}"
                self.register(repo, version, art["digest"], art["revision"], signer)
        self.save_registry()
        (self.cwd / "bin").mkdir()
        for tool in ("crane", "cosign", "gh", "git"):
            script = self.cwd / "bin" / tool
            script.write_text(REGISTRY)
            script.chmod(0o755)
        (self.cwd / "release-plan.json").write_text('{"nextRelease":{"notes":"candidate notes"}}')
        self.env = dict(os.environ, PATH=str(self.cwd / "bin") + os.pathsep + os.environ["PATH"],
                        GITHUB_SHA=COMMIT, RC_SOURCE=COMMIT, GITHUB_ENV=str(self.cwd / "env"))

    def register(self, repo, version, digest, revision, signer):
        config = shasum((repo + version).encode())
        record = {"digest": digest, "revision": revision, "config": config, "signer": signer}
        self.registry[repo + ":" + version] = self.registry[repo + "@" + digest] = record
        self.registry[repo + "@" + config] = {"name": repo.split("/")[-1], "version": version}

    def save_registry(self):
        (self.cwd / "registry.json").write_text(json.dumps(self.registry))

    def cli(self, *args, ok=True):
        result = subprocess.run([sys.executable, SCRIPT, *args], cwd=self.cwd, capture_output=True,
                                env=dict(self.env, EXPECTED_VERSION="0.9.0" if args[0] == "stable" else RC))
        self.assertEqual(result.returncode == 0, ok, result.stderr.decode())

    def test_candidate_retry_frozen_pins_and_promotion(self):
        self.cli("candidate")
        directory = self.cwd / "assets"
        original = {p.name: p.read_bytes() for p in directory.iterdir()}
        self.assertEqual(original["components.lock.json"], self.lock.read_bytes())
        self.assertEqual(json.loads(original["release-manifest.json"])["candidate"], "v" + RC)
        self.cli("candidate")
        self.assertEqual(original, {p.name: p.read_bytes() for p in directory.iterdir()})
        directory.rename(self.cwd / "published")
        release = {"isDraft": False, "isPrerelease": True, "assets": [
            {"name": n, "digest": shasum(data)} for n, data in original.items()]}
        (self.cwd / "release.json").write_text(json.dumps(release))
        (self.cwd / "release-plan.json").unlink()
        self.cli("stable")
        self.assertEqual(original, {p.name: p.read_bytes() for p in directory.iterdir()})
        self.assertEqual((self.cwd / "env").read_text(), "CANDIDATE_TAG=v" + RC + "\n")
        self.env["RC_SOURCE"] = "c" * 40
        self.cli("stable", ok=False)
        self.env["RC_SOURCE"] = COMMIT
        (self.cwd / "published/install.yaml").write_text("modified")
        self.cli("stable", ok=False)

    def test_pin_update(self):
        name = "keystone-operator"
        for kind in ("chart", "image"):
            pin = self.pins["components"][name][kind]
            self.register(pin["repository"], "8.1.2", shasum(kind.encode()), COMMIT,
                          "https://github.com/C5C3/cobaltcore/.github/workflows/component-release.yaml@refs/heads/main")
        self.save_registry()
        self.env["COMPONENT_SOURCE"] = "d" * 40
        self.cli("capture", "--component", name, "--version", "8.1.2", ok=False)
        self.assertEqual(json.loads(self.lock.read_bytes()), self.pins)
        del self.env["COMPONENT_SOURCE"]
        self.cli("capture", "--component", name, "--version", "8.1.2")
        updated = json.loads(self.lock.read_bytes())
        new_pin = updated["components"].pop(name)
        self.pins["components"].pop(name)
        self.assertEqual(updated, self.pins)
        self.assertEqual(new_pin["version"], "8.1.2")
        self.assertEqual(new_pin["chart"]["revision"], COMMIT)
        self.cli("candidate")

    def test_registry_drift_and_untrusted_signer(self):
        pin = self.pins["components"]["barbican-operator"]
        chart = pin["chart"]
        record = self.registry[chart["repository"] + ":" + pin["version"]]
        record["digest"] = shasum(b"different")
        self.save_registry()
        self.cli("candidate", ok=False)
        record.update(digest=chart["digest"], revision="0" * 40)
        self.save_registry()
        self.cli("candidate", ok=False)
        record.update(revision=chart["revision"], signer="https://github.com/untrusted")
        self.save_registry()
        self.cli("candidate", ok=False)
        self.assertFalse((self.cwd / "assets").exists())

    def test_register_and_pin_first_component_release(self):
        name = "keystone-operator"
        catalog_bytes = self.catalog.read_bytes()
        catalog = json.loads(catalog_bytes)
        del catalog["components"][name]
        self.catalog.write_text(json.dumps(catalog))
        adopted = self.cwd / "releases/component-adoption.json"
        adoption = json.loads(adopted.read_bytes())
        del adoption[name]
        adopted.write_text(json.dumps(adoption))
        del self.pins["components"][name]
        self.lock.write_text(json.dumps(self.pins))

        # The module and chart are present but publication is opt-in.
        self.cli("verify")
        self.cli("capture", "--component", name, "--version", "8.1.2", ok=False)
        self.catalog.write_bytes(catalog_bytes)
        self.cli("verify", ok=False)

        signer = "https://github.com/C5C3/cobaltcore/.github/workflows/component-release.yaml@refs/heads/main"
        for kind, repo in (("chart", f"ghcr.io/c5c3/charts/{name}"), ("image", f"ghcr.io/c5c3/{name}")):
            self.register(repo, "8.1.2", shasum(kind.encode()), COMMIT, signer)
        self.save_registry()
        self.cli("capture", "--component", name, "--version", "8.1.2")
        self.cli("candidate")
        pinned = json.loads(self.lock.read_bytes())
        self.assertEqual(pinned["components"][name]["version"], "8.1.2")
        self.lock.unlink()
        self.cli("capture")
        self.assertEqual(json.loads(self.lock.read_bytes()), pinned)


if __name__ == "__main__":
    unittest.main()
