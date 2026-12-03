#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
# SPDX-License-Identifier: Apache-2.0

"""Adopt verified legacy artifacts and publish immutable OCI component versions.

Preserve release history at cutover and make publication safe to retry.
"""

import argparse
import gzip
import hashlib
import io
import json
import os
import re
import subprocess
import tarfile
import time
from pathlib import Path

DIGEST = r"sha256:[0-9a-f]{64}"
ISSUER = "https://token.actions.githubusercontent.com"
LEGACY_SIGNER = "https://github.com/C5C3/cobaltcore/.github/workflows/ci.yaml@refs/heads/main"
INDEX = "application/vnd.oci.image.index.v1+json"
MANIFEST = "application/vnd.oci.image.manifest.v1+json"
HELM_CONFIG = "application/vnd.cncf.helm.config.v1+json"
HELM_LAYER = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
CATALOG = Path(".github/actions/semantic-release/components.json")


def command(*args, data=None):
    return subprocess.run(args, input=data, stdout=subprocess.PIPE, check=True).stdout


def encode(value):
    return json.dumps(value, separators=(",", ":"), sort_keys=True).encode()


def descriptor(media_type, data):
    return {"mediaType": media_type, "digest": "sha256:" + hashlib.sha256(data).hexdigest(), "size": len(data)}


def head(ref):
    """Return None only when the registry confirms a missing manifest."""
    result = subprocess.run(["regctl", "manifest", "head", ref, "--require-digest"], capture_output=True)
    if result.returncode:
        error = result.stderr.decode()
        if re.search(r"\[http 404\]|\bMANIFEST_UNKNOWN\b", error, re.I):
            return None
        raise RuntimeError(f"Cannot inspect {ref}: {error}")
    digest = result.stdout.decode().strip()
    if not re.fullmatch(DIGEST, digest):
        raise ValueError(f"Invalid registry digest for {ref}: {digest}")
    return digest


def verify_legacy_artifact(repo, digest, source):
    command("cosign", "verify", "--certificate-github-workflow-sha", source,
            "--certificate-identity", LEGACY_SIGNER, "--certificate-oidc-issuer", ISSUER, repo + "@" + digest)


def capture(name, version, source):
    """Refresh one cutover entry after a maintainer identifies the original CI commit."""
    if not re.fullmatch(r"[a-z0-9-]+", name) or not re.fullmatch(r"\d+\.\d+\.\d+", version):
        raise ValueError("Invalid component or version")
    if not re.fullmatch(r"[0-9a-f]{40}", source):
        raise ValueError("Expected the full original signing commit")
    pin = {"version": version}
    for kind in (["chart"] if name == "target-cluster-access" else ["chart", "image"]):
        repo = ("ghcr.io/c5c3/charts/" if kind == "chart" else "ghcr.io/c5c3/") + name
        versions = json.loads(command("regctl", "tag", "ls", repo, "--format", "{{json .Tags}}"))
        numeric = [v for v in versions if re.fullmatch(r"\d+\.\d+\.\d+", v)]
        if not numeric or max(numeric, key=lambda v: tuple(map(int, v.split(".")))) != version:
            raise ValueError(f"{version} must be the latest published stable version of {repo}")
        digest = head(f"{repo}:{version}")
        if digest is None:
            raise ValueError(f"Missing artifact {repo}:{version}")
        verify_legacy_artifact(repo, digest, source)
        pin[kind] = {"repository": repo, "digest": digest, "revision": source}
    return pin


def adopt(path):
    """Seed Git history from reviewed legacy artifacts after the old publisher stops.

    A new component has no adoption entry. Its first release goes through
    the normal planner using the starting version in the release catalog.
    """
    pins = json.loads(path.read_text())
    names = json.loads(command("node", ".github/actions/semantic-release/components.mjs", "inventory"))
    pending = []
    for name, pin in pins.items():
        if name not in names:
            continue  # Retired components retain their historical adoption evidence.
        version = pin["version"]
        if not re.fullmatch(r"(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)", version):
            raise ValueError(f"Invalid adoption version for {name}")
        tag = f"{name}-v{version}"
        source = pin["chart"]["revision"]
        if not re.fullmatch(r"[0-9a-f]{40}", source):
            raise ValueError(f"Invalid original revision for {tag}")
        command("git", "merge-base", "--is-ancestor", source, "HEAD")
        if command("git", "tag", "--list", tag).strip():
            # Adoption runs during candidate preparation. After the first adoption,
            # newer versions can exist in GHCR. The original tag must still
            # point to the commit that signed this version.
            if command("git", "rev-parse", tag + "^{commit}").decode().strip() != source:
                raise ValueError(f"Adopted tag {tag} moved")
            continue
        if pin != capture(name, version, source):
            raise ValueError(f"Reviewed artifacts of {tag} differ from the verified registry content")
        pending.append((tag, source))
    # Check every outstanding pin before creating tags. The atomic push lets
    # the planner see all of these historical baselines together.
    for tag, source in pending:
        command("git", "tag", tag, source)
    if pending:
        command("git", "-c", "credential.https://github.com.helper=!gh auth git-credential",
                "push", "--atomic", "origin", *["refs/tags/" + tag for tag, _ in pending])


def canonical_archive(path):
    # Helm stamps the chart files and gzip header with wall clock time. Normalize
    # both so a fresh runner can recover the same digest after a partial upload.
    compressed = io.BytesIO()
    with tarfile.open(path, "r:gz") as source, gzip.GzipFile(fileobj=compressed, mode="wb", mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.GNU_FORMAT) as dest:
            for member in sorted(source, key=lambda item: item.name):
                if not member.isfile():
                    raise ValueError("Unexpected non-file in chart: " + member.name)
                entry = tarfile.TarInfo(member.name)
                entry.mode, entry.size = 0o644, member.size
                dest.addfile(entry, source.extractfile(member))
    return compressed.getvalue()


def push_manifest(repo, version, manifest, blobs=()):
    """Publish an unused version or resume when its manifest already matches byte for byte."""
    data = encode(manifest)
    expected = descriptor(manifest["mediaType"], data)["digest"]
    ref = repo + ":" + version
    for delay in (0, 5, 15):
        time.sleep(delay)
        current = head(ref)
        if current == expected:
            return repo + "@" + expected
        if current:
            raise ValueError(f"Immutable tag {ref} already points to {current}, expected {expected}")
        try:
            for blob in blobs:
                command("regctl", "blob", "put", repo, data=blob)
            command("regctl", "manifest", "put", ref, "--content-type", manifest["mediaType"], data=data)
        except subprocess.CalledProcessError:
            # A timeout can occur after the registry accepted the PUT. Inspect
            # the tag before sending the same bytes on the next attempt.
            continue
        if head(ref) == expected:
            return repo + "@" + expected
    if head(ref) == expected:
        return repo + "@" + expected
    raise RuntimeError(f"Registry did not confirm {ref} at {expected}")


def publish(name, version, source, directory):
    import yaml  # Ubuntu's python3-yaml, used to read Helm's own chart metadata.

    annotations = {"org.opencontainers.image.revision": source, "org.opencontainers.image.version": version,
                   "org.opencontainers.image.source": "https://github.com/C5C3/cobaltcore"}
    pins = {}
    if name != "target-cluster-access":
        repo = "ghcr.io/c5c3/" + name
        children = []
        for arch in ("amd64", "arm64"):
            files = list((directory / ("component-" + name + "-" + arch)).iterdir())
            if len(files) != 1 or not re.fullmatch(r"[0-9a-f]{64}", files[0].name):
                raise ValueError(f"Expected one {arch} manifest digest for {name}")
            digest = "sha256:" + files[0].name
            raw = command("regctl", "manifest", "get", repo + "@" + digest, "--format", "raw-body")
            manifest = json.loads(raw)
            child = descriptor(MANIFEST, raw)
            if manifest["mediaType"] != MANIFEST or child["digest"] != digest:
                raise ValueError(f"Invalid {arch} manifest digest or media type")
            config = json.loads(command("regctl", "blob", "get", repo, manifest["config"]["digest"]))
            # The artifact directory names the intended runner. Read the
            # image config to confirm what platform that runner actually built.
            if (config["os"], config["architecture"]) != ("linux", arch):
                raise ValueError(f"Wrong platform for {repo}@{digest}")
            child["platform"] = {"os": "linux", "architecture": arch}
            children.append(child)
        index = {"schemaVersion": 2, "mediaType": INDEX, "manifests": children, "annotations": annotations}
        pins["image"] = push_manifest(repo, version, index)
    archive = Path(f"{name}-{version}.tgz")
    metadata = yaml.safe_load(command("helm", "show", "chart", str(archive)))
    if (metadata["name"], metadata["version"], metadata["appVersion"]) != (name, version, version):
        raise ValueError("Packaged chart does not match the planned component")
    chart, config = canonical_archive(archive), encode(metadata)
    manifest = {"schemaVersion": 2, "mediaType": MANIFEST, "config": descriptor(HELM_CONFIG, config),
                "layers": [descriptor(HELM_LAYER, chart)], "annotations": annotations}
    pins["chart"] = push_manifest("ghcr.io/c5c3/charts/" + name, version, manifest, (config, chart))
    for ref in pins.values():
        subprocess.run(["hack/ci-cosign-sign.sh", ref], check=True)
    pin = {"version": version}
    for kind, ref in pins.items():
        repository, digest = ref.split("@")
        pin[kind] = {"repository": repository, "digest": digest, "revision": source}
    Path(name + ".pins.json").write_text(json.dumps(pin, indent=2, sort_keys=True) + "\n")
    print(json.dumps(pin, indent=2))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("adopt")
    refresh = sub.add_parser("capture")
    for arg in ("name", "version", "source"):
        refresh.add_argument(arg)
    pub = sub.add_parser("publish")
    pub.add_argument("name")
    pub.add_argument("version")
    pub.add_argument("source")
    pub.add_argument("directory", type=Path)
    args = parser.parse_args()
    if args.command in ("capture", "publish") and args.name not in json.loads(CATALOG.read_bytes())["components"]:
        parser.error(f"Unregistered component: {args.name}")
    if args.command == "adopt":
        adopt(Path("releases/component-adoption.json"))
    elif args.command == "capture":
        print(json.dumps(capture(args.name, args.version, args.source), indent=2, sort_keys=True))
    else:
        if not re.fullmatch(r"[a-z0-9-]+", args.name) or not re.fullmatch(r"\d+\.\d+\.\d+", args.version):
            parser.error("Invalid component name or version")
        if args.source != os.environ["GITHUB_SHA"] or args.source != command("git", "rev-parse", "HEAD").decode().strip():
            parser.error("Source differs from release checkout")
        publish(args.name, args.version, args.source, args.directory)


if __name__ == "__main__":
    main()
