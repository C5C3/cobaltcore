# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
# SPDX-License-Identifier: Apache-2.0

"""Test candidate assembly, stable promotion, and frozen release plans with read-only fixtures.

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
INVENTORY = Path(".github/actions/semantic-release/components.mjs")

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
    elif args == ["rev-parse", "--verify", "refs/tags/keystone-operator-v8.1.2^{commit}"]: print(os.environ.get("COMPONENT_SOURCE",os.environ["GITHUB_SHA"]))
    elif args[:2] == ["rev-parse", "--verify"] and args[2] in ["refs/tags/"+name+"-v0.1.0^{commit}" for name in ("barbican-operator","keystone-operator","target-cluster-access")]: print(os.environ.get("COMPONENT_SOURCE", os.environ["GITHUB_SHA"]))
    elif args == ["rev-parse","HEAD"]: print(os.environ.get("CHECKOUT_SHA", os.environ["GITHUB_SHA"]))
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
        # Use a small series and separate fixtures for the signed registry and saved plan.
        def write(path, content):
            path = self.cwd / path
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(content)

        names = ("barbican-operator", "keystone-operator", "target-cluster-access")
        components = {}
        for name in names:
            pin = {"version": "0.1.0"}
            for kind in (["chart"] if name == "target-cluster-access" else ["chart", "image"]):
                prefix = "ghcr.io/c5c3/charts/" if kind == "chart" else "ghcr.io/c5c3/"
                pin[kind] = {"repository": prefix + name, "revision": COMMIT, "digest": shasum((name + kind).encode())}
            components[name] = pin
        upstream_revision = "b" * 40
        upstream = {"openbao-operator": {"version": "0.5.3"}}
        for kind, repository in (("chart", "charts/openbao-operator"), ("image", "openbao-operator"),
                                 ("init", "openbao-init"), ("backup", "openbao-backup"), ("upgrade", "openbao-upgrade")):
            upstream["openbao-operator"][kind] = {"repository": "ghcr.io/kubebao/" + repository,
                                                  "revision": upstream_revision, "digest": shasum(kind.encode())}
        self.pins = {"schemaVersion": 1, "components": components, "upstream": upstream}
        write(INVENTORY, "console.log(JSON.stringify(" + json.dumps(names) + "))")
        bases = Path("deploy/bases/operators")
        source = bases / "sources/openbao-operator.yaml"
        upstream_chart = upstream["openbao-operator"]["chart"]
        write(source, json.dumps({"spec": {"url": "oci://" + upstream_chart["repository"],
                                           "ref": {"tag": "0.5.3", "digest": upstream_chart["digest"]}}}))
        write(bases / "namespaces.yaml", json.dumps({"kind": "Namespace", "metadata": {"name": "test"}}))
        for name in ("barbican-operator", "keystone-operator", "openbao-operator"):
            write(bases / f"releases/{name}.yaml", json.dumps({
                "kind": "HelmRelease", "metadata": {"name": name, "namespace": "test"}, "spec": {},
            }))
        self.lock = self.cwd / "components.lock.json"
        self.registry = {}
        for name, p in (self.pins["components"] | self.pins["upstream"]).items():
            for kind, art in p.items():
                if kind == "version":
                    continue
                repo, version = art["repository"], p["version"]
                signer = "https://github.com/C5C3/cobaltcore/.github/workflows/component-release.yaml@refs/heads/release/0.9"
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
        self.plan = self.cwd / "release-plan.json"
        self.release = {"gitHead": COMMIT, "gitTag": "v" + RC, "notes": "candidate notes"}
        self.plan.write_text(json.dumps({"nextRelease": self.release, "components": components}))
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
        self.cli("capture-upstream")
        self.assertEqual(json.loads(self.plan.read_bytes())["upstream"], self.pins["upstream"])
        self.cli("candidate")
        directory = self.cwd / "assets"
        original = {p.name: p.read_bytes() for p in directory.iterdir()}
        self.assertEqual(json.loads(original["components.lock.json"]), self.pins)
        self.assertEqual(json.loads(original["release-manifest.json"])["candidate"], "v" + RC)
        self.cli("candidate")
        self.assertEqual(original, {p.name: p.read_bytes() for p in directory.iterdir()})
        directory.rename(self.cwd / "published")
        release = {"isDraft": False, "isPrerelease": True, "assets": [
            {"name": n, "digest": shasum(data)} for n, data in original.items()]}
        (self.cwd / "release.json").write_text(json.dumps(release))
        # A later commit landed on the release branch after this RC passed testing.
        self.env.update(GITHUB_SHA="d" * 40, CHECKOUT_SHA=COMMIT, COMPONENT_SOURCE=COMMIT)
        promotion = {"nextRelease": {"gitTag": "v0.9.0", "gitHead": COMMIT}}
        self.plan.write_text(json.dumps({**promotion, "candidateTag": "v0.9.0-rc.1"}))
        self.cli("stable", ok=False)
        self.plan.write_text(json.dumps({**promotion, "candidateTag": "v" + RC}))
        self.cli("stable")
        self.assertEqual(original, {p.name: p.read_bytes() for p in directory.iterdir()})
        self.assertEqual((self.cwd / "env").read_text(), "CANDIDATE_TAG=v" + RC + "\n")
        self.env["RC_SOURCE"] = "c" * 40
        self.cli("stable", ok=False)
        self.env["RC_SOURCE"] = COMMIT
        (self.cwd / "published/install.yaml").write_text("modified")
        self.cli("stable", ok=False)

    def test_select_new_signed_version_from_plan(self):
        name = "keystone-operator"
        pin = self.pins["components"][name]
        signer = "https://github.com/C5C3/cobaltcore/.github/workflows/component-release.yaml@refs/heads/release/0.9"
        for kind in ("chart", "image"):
            artifact = pin[kind]
            artifact.update(digest=shasum(kind.encode()), revision=COMMIT)
            self.register(artifact["repository"], "8.1.2", artifact["digest"], COMMIT, signer)
        pin["version"] = "8.1.2"
        self.plan.write_text(json.dumps({"nextRelease": self.release, "components": self.pins["components"]}))
        self.save_registry()
        self.cli("capture-upstream")
        self.env["COMPONENT_SOURCE"] = "d" * 40
        self.cli("candidate", ok=False)
        del self.env["COMPONENT_SOURCE"]
        self.cli("candidate")
        self.assertEqual(json.loads((self.cwd / "assets/components.lock.json").read_bytes()), self.pins)

        chart = pin["chart"]
        record = self.registry[chart["repository"] + ":" + pin["version"]]
        record["signer"] = signer + "-unrelated"
        self.save_registry()
        self.cli("candidate", ok=False)

    def test_registry_drift_and_untrusted_signer(self):
        self.cli("capture-upstream")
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

    def test_stale_plan_or_incomplete_inventory(self):
        self.cli("capture-upstream")
        plan = json.loads(self.plan.read_bytes())
        lock = dict(self.pins)
        del lock["components"]["keystone-operator"]
        self.lock.write_text(json.dumps(lock))
        self.cli("verify", ok=False)
        self.plan.write_text(json.dumps({**plan, "components": lock["components"]}))
        self.cli("candidate", ok=False)
        self.plan.write_text(json.dumps(plan))
        self.env["GITHUB_SHA"] = "d" * 40
        self.cli("candidate", ok=False)
        self.assertFalse((self.cwd / "assets").exists())


if __name__ == "__main__":
    unittest.main()
