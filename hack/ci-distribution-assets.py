# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Pin verified components by digest and assemble or promote distribution assets.

Keep each build reproducible and reuse the candidate bundle for stable promotion.
"""

import argparse
import base64
import concurrent.futures
import fcntl
import hashlib
import json
import os
import re
import subprocess
import tempfile
from pathlib import Path

LOCK = Path("distribution/components.lock.json")
CATALOG = Path(".github/actions/semantic-release/components.json")
ASSETS = Path("assets")
MANIFEST = "release-manifest.json"
SUMS = "SHA256SUMS"
FILES = {LOCK.name, MANIFEST, "install.yaml", "COMPONENTS.md", "RELEASE_NOTES.md"}
TARGET = "target-cluster-access"
RELEASES = Path("deploy/bases/operators/releases")
OPENBAO = Path("deploy/bases/operators/sources/openbao-operator.yaml")
SHA = r"[0-9a-f]{40}"
DIGEST = r"sha256:[0-9a-f]{64}"
VERSION = r"(?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*)){2}"
ISSUER = "https://token.actions.githubusercontent.com"
CI_IDENTITY = "https://github.com/C5C3/cobaltcore/.github/workflows/{}@refs/heads/main"
LEGACY_SIGNER = re.escape(CI_IDENTITY.format("ci.yaml"))
COMPONENT_SIGNER = re.escape(CI_IDENTITY.format("component-release.yaml"))
ADOPTION = Path("releases/component-adoption.json")
CHART_LAYER = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"


def require(ok, message):
    if not ok:
        raise ValueError(message)


def run(*args, data=None):
    return subprocess.check_output(args, input=data)


def yaml_file(path):
    return json.loads(run("yq", "-o=json", ".", path))


def encoded(data):
    return (json.dumps(data, indent=2, sort_keys=True) + "\n").encode()


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def inventory():
    names = json.loads(CATALOG.read_bytes())["components"]
    require(isinstance(names, dict) and TARGET in names and "openbao-operator" not in names,
            f"Invalid owned component inventory in {CATALOG}")
    charts = {}
    for name in names:
        if name == TARGET:
            path = Path("deploy/bases") / name / "Chart.yaml"
        else:
            require(re.fullmatch(r"[a-z0-9]+(?:-[a-z0-9]+)*-operator", name),
                    f"Invalid operator name in {CATALOG}: {name}")
            path = Path("operators") / name.removesuffix("-operator") / "helm" / name / "Chart.yaml"
        require(path.is_file() and ("name: " + name) in path.read_text().splitlines(),
                f"Missing or incorrect component chart: {path}")
        charts[name] = path
    return charts


def verify_signature(ref, revision, identity):
    args = ["cosign", "verify", "--certificate-identity-regexp", "^" + identity + "$",
            "--certificate-oidc-issuer", ISSUER, "--certificate-github-workflow-sha", revision]
    run(*args, ref)


def signing_revision(ref):
    # Discover the candidate revision from Fulcio's GitHub workflow SHA extension.
    # verify_signature subsequently authenticates the digest, issuer, SHA and identity.
    signatures = run("cosign", "download", "signature", ref).splitlines()
    for raw in signatures:
        cert = json.loads(raw).get("verificationMaterial", {}).get("certificate", {}).get("rawBytes")
        if cert:
            metadata = run("openssl", "x509", "-inform", "DER", "-noout", "-text",
                           data=base64.b64decode(cert)).decode()
            match = re.search(r"1\.3\.6\.1\.4\.1\.57264\.1\.3:\s*(" + SHA + r")\b", metadata)
            if match:
                return match[1]
    raise ValueError(f"No GitHub signing revision found for {ref}")


def resolve(repository, version, kind, identity, pin=None):
    """Capture a signed tag by digest, or recheck the digest and revision in an existing pin."""
    tag = f"{repository}:{version}"
    actual = run("crane", "digest", tag).decode().strip()
    require(re.fullmatch(DIGEST, actual), f"Invalid registry digest for {tag}")
    if pin is not None:
        require(pin.get("repository") == repository and actual == pin.get("digest"),
                f"Repository or digest differs for {tag}: registry returned {actual}")
    ref = f"{repository}@{actual}"
    manifest = json.loads(run("crane", "manifest", ref))
    annotation = manifest.get("annotations", {}).get("org.opencontainers.image.revision")
    # Older charts can lack a source annotation. During capture their
    # signing certificate supplies the SHA. During verification the reviewed
    # pin supplies it, so a tag moving to a different build fails the check.
    revision = (annotation or signing_revision(ref)) if pin is None else pin.get("revision")
    require(isinstance(revision, str) and re.fullmatch(SHA, revision), f"Invalid revision for {tag}")
    if annotation or (kind == "image" and identity in {LEGACY_SIGNER, COMPONENT_SIGNER}):
        require(annotation == revision, f"Source revision differs for {ref}")
    verify_signature(ref, revision, identity)
    if kind == "chart":
        require(manifest["config"]["mediaType"] == "application/vnd.cncf.helm.config.v1+json"
                and len([x for x in manifest["layers"] if x["mediaType"] == CHART_LAYER]) == 1,
                f"Expected a Helm OCI chart at {ref}")
        metadata = json.loads(run("crane", "blob", repository + "@" + manifest["config"]["digest"]))
        require(metadata["name"] == repository.split("/")[-1] and metadata["version"] == version,
                f"Chart metadata differs for {tag}")
    return {"repository": repository, "revision": revision, "digest": actual}


def owned(name, version, selected=None):
    require(re.fullmatch(VERSION, version), f"Expected a stable component version for {name}")
    kinds = {"chart": f"ghcr.io/c5c3/charts/{name}"}
    if name != TARGET:
        kinds["image"] = f"ghcr.io/c5c3/{name}"
    if selected is not None:
        require(set(selected) == {"version", *kinds}, f"Wrong artifact set for {name}")
    baseline = json.loads(ADOPTION.read_bytes()).get(name)
    # Accept the legacy CI identity only for the version recorded at cutover.
    # Every later version must carry the component workflow's signature and
    # have a matching component Git tag at the signed commit.
    legacy = baseline is not None and baseline["version"] == version
    if legacy and selected is not None:
        require(selected == baseline, f"Adopted version changed for {name}:{version}")
    signer = LEGACY_SIGNER if legacy else COMPONENT_SIGNER
    result = {"version": version}
    for kind, repo in kinds.items():
        expected = baseline[kind] if legacy else (selected[kind] if selected is not None else None)
        result[kind] = resolve(repo, version, kind, signer, expected)
    if selected is not None:
        require(result == selected, f"Unexpected artifact fields in the pin for {name}:{version}")
    source = result["chart"]["revision"]
    if "image" in result:
        require(source == result["image"]["revision"], f"Chart and image source commits differ for {name}:{version}")
    if not legacy:
        tag = f"refs/tags/{name}-v{version}"
        require(run("git", "rev-parse", "--verify", tag + "^{commit}").decode().strip() == source,
                f"Component tag differs from signed source revision: {tag}")
    return result


def openbao(selected=None):
    source = yaml_file(OPENBAO)["spec"]
    version = source["ref"]["tag"]
    repository = source["url"].removeprefix("oci://")
    identity = re.escape("https://github.com/kubebao/openbao-operator/.github/workflows/"
                         f"release.yml@refs/tags/{version}")
    result = {"version": version, "chart": resolve(repository, version, "chart", identity,
                                                   None if selected is None else selected["chart"])}
    require(result["chart"]["digest"] == source["ref"]["digest"], "OpenBao digest differs from deployment")
    image_signer = re.escape("https://github.com/kubebao/openbao-operator/.github/workflows/"
                             f"reusable-build.yml@refs/tags/{version}")
    def image(name):
        repo = "ghcr.io/kubebao/openbao-" + name
        return resolve(repo, version, "image", image_signer,
                       None if selected is None else selected["image" if name == "operator" else name])
    for name in ("operator", "init", "backup", "upgrade"):
        result["image" if name == "operator" else name] = image(name)
    return result


def verify_lock(lock):
    require(lock.keys() == {"schemaVersion", "components", "upstream"}, "Unexpected lock fields")
    components = lock["components"]
    require(lock["schemaVersion"] == 1 and components.keys() == inventory().keys(),
            "Expected exactly the owned component inventory")
    require(lock["upstream"].keys() == {"openbao-operator"}, "Expected the reviewed upstream inventory")
    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
        checks = [pool.submit(owned, name, pin["version"], pin) for name, pin in components.items()]
        for check in checks:
            check.result()
    require(openbao(lock["upstream"]["openbao-operator"]) == lock["upstream"]["openbao-operator"],
            "Upstream pin differs from deployment")


def capture(name, version):
    # Serialize read/modify/replace so concurrent pin refreshes preserve each other's edits.
    LOCK.parent.mkdir(exist_ok=True)
    directory = os.open(LOCK.parent, os.O_RDONLY)
    try:
        fcntl.flock(directory, fcntl.LOCK_EX)
        update_lock(name, version)
    finally:
        os.close(directory)


def update_lock(name, version):
    charts = inventory()
    if name:
        require(name in {*charts, "openbao-operator"} and version, "Specify one component and its exact version")
        lock = json.loads(LOCK.read_bytes())
        if name == "openbao-operator":
            pin = openbao()
            require(pin["version"] == version, "Update the OpenBao deployment pin first")
            lock["upstream"][name] = pin
        else:
            old = lock["components"].get(name)
            # Selecting the same version again verifies the reviewed digest.
            # Selecting a different version captures its signed artifacts.
            lock["components"][name] = owned(name, version, old if old and old["version"] == version else None)
    else:
        require(not LOCK.exists(), "Bootstrap requires an absent lock; update one component at a time")
        require(not version, "--version requires --component")
        adopted = json.loads(ADOPTION.read_bytes())
        def current(item):
            component, path = item
            # A legacy release can predate component Git tags. For those
            # charts, start with the checkout's chart version. For components
            # added later, select the newest stable tag reachable from this branch.
            if component in adopted:
                return component, owned(component, yaml_file(path)["version"])
            prefix = component + "-v"
            tags = run("git", "tag", "--merged", "HEAD", "--sort=-version:refname",
                       "--list", prefix + "*").decode().splitlines()
            versions = (tag.removeprefix(prefix) for tag in tags)
            published = next((v for v in versions if re.fullmatch(VERSION, v)), None)
            require(published, f"No released component tag for {component}")
            return component, owned(component, published)
        with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
            components = dict(pool.map(current, charts.items()))
        lock = {"schemaVersion": 1, "components": components, "upstream": {"openbao-operator": openbao()}}
    with tempfile.NamedTemporaryFile(dir=LOCK.parent, delete=False) as tmp:
        tmp.write(encoded(lock))
    os.chmod(tmp.name, 0o644)
    os.replace(tmp.name, LOCK)


def installation(lock):
    items = []
    for name, pin in sorted((lock["components"] | lock["upstream"]).items()):
        chart = pin["chart"]
        source = {"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "OCIRepository",
                  "metadata": {"name": name, "namespace": "flux-system"},
                  "spec": {"interval": "30m", "url": "oci://" + chart["repository"],
                           "ref": {"digest": chart["digest"]},
                           "layerSelector": {"mediaType": CHART_LAYER, "operation": "copy"}}}
        items.append(source)
        if name == TARGET:
            # Each target cluster supplies its own placement namespaces.
            # The management inventory exposes the chart for that separate install.
            continue
        path = (Path("deploy/bases/controlplane-operator/helmrelease.yaml") if name == "c5c3-operator"
                else RELEASES / f"{name}.yaml")
        release = yaml_file(path)
        spec = release["spec"]
        spec.pop("chart", None)
        spec["chartRef"] = {"kind": "OCIRepository", "name": name, "namespace": "flux-system"}
        if "image" in pin:
            # Deployments tracking :latest can supply its digest from a
            # ConfigMap. The bundle takes that digest from the signed pin and
            # keeps the other Helm values supplied by the deployment.
            spec["valuesFrom"] = [v for v in spec.get("valuesFrom", [])
                                  if v["name"] != "operator-image-digests" and
                                  v["name"] != f"{name}-image-digest"]
            if not spec["valuesFrom"]:
                del spec["valuesFrom"]
            spec.setdefault("values", {}).setdefault("image", {}).update(
                repository=pin["image"]["repository"], tag=pin["version"], digest=pin["image"]["digest"])
        if name == "openbao-operator":
            spec["values"]["helperImages"] = {
                key: pin[key]["repository"] + "@" + pin[key]["digest"] for key in ("init", "backup", "upgrade")
            }
        items.append(release)
    required = {item["metadata"]["namespace"] for item in items if item["kind"] == "HelmRelease"}
    definitions = json.loads(run("yq", "eval-all", "-o=json", "[.]", RELEASES.parent / "namespaces.yaml"))
    namespaces = [ns for ns in definitions if ns["kind"] == "Namespace" and ns["metadata"]["name"] in required]
    require({ns["metadata"]["name"] for ns in namespaces} == required, "Missing release namespace")
    return encoded({"apiVersion": "v1", "kind": "List", "items": namespaces + items})


def component_list(lock, install):
    releases = [r for r in json.loads(install)["items"] if r["kind"] == "HelmRelease"]
    dependencies = {(dep.get("namespace", r["metadata"]["namespace"]), dep["name"])
                    for r in releases for dep in r["spec"].get("dependsOn", [])}
    selected = {(r["metadata"]["namespace"], r["metadata"]["name"]) for r in releases}
    prerequisites = ", ".join(f"`{ns}/{name}`" for ns, name in sorted(dependencies - selected))
    lines = ["# Selected components", "",
             "Install Flux with its source and Helm controllers, K-ORC for the control plane, and "
             f"the following prerequisite Helm releases: {prerequisites}. Apply the management "
             "inventory with `kubectl apply -f install.yaml`. Stand-alone consumers can use the "
             "same pinned chart and image independently. The configuredWorkloadSeries in release-manifest.json "
             "lists repository source inputs for OpenStack workloads. Workload image selection and "
             "compatibility qualification are separate from installing these operators.", "",
             "| Component | Version | Artifact | Immutable reference | Source revision |",
             "| --- | --- | --- | --- | --- |"]
    for name, pin in sorted((lock["components"] | lock["upstream"]).items()):
        for kind in ("chart", "image", "init", "backup", "upgrade"):
            if kind in pin:
                art = pin[kind]
                lines.append(f"| {name} | {pin['version']} | {kind} | "
                             f"`{art['repository']}@{art['digest']}` | `{art['revision']}` |")
    target = lock["components"][TARGET]["chart"]
    lines += ["", "On each registered target cluster, supply your placement namespaces in a values "
              "file and install the access chart separately:", "", "```sh",
              f"chart={target['repository']}", f"manifest={target['digest']}",
              "layer=$(crane manifest \"$chart@$manifest\" | jq -er "
              "'first(.layers[] | select(.mediaType == \"application/vnd.cncf.helm.chart.content.v1.tar+gzip\") | .digest)')",
              "crane blob \"$chart@$layer\" > target-cluster-access.tgz",
              "helm upgrade --install target-cluster-access ./target-cluster-access.tgz -f target-values.yaml", "```", ""]
    return "\n".join(lines).encode()


def write_assets(content):
    ASSETS.mkdir(exist_ok=True)
    require(not (set(p.name for p in ASSETS.iterdir()) - content.keys()), "Unexpected distribution assets")
    for name, data in content.items():
        (ASSETS / name).write_bytes(data)


def checksums(content, commit):
    return (f"# Source commit {commit}\n" + "".join(
        f"{digest(data)[7:]}  {name}\n" for name, data in sorted(content.items()))).encode()


def release_manifest(lock_bytes, tag, commit):
    series = {}
    for path in sorted(Path("releases").glob("*/source-refs.yaml")):
        series[path.parent.name] = {"sourceRefs": yaml_file(path), "sourceFile": path.as_posix(),
                                    "sourceFileDigest": digest(path.read_bytes())}
    return {**json.loads(lock_bytes), "candidate": tag, "sourceRevision": commit,
            "lockDigest": digest(lock_bytes), "installation": "install.yaml",
            "configuredWorkloadSeries": series}


def candidate(tag, commit):
    lock_bytes = LOCK.read_bytes()
    lock = json.loads(lock_bytes)
    verify_lock(lock)
    plan = json.loads(Path("release-plan.json").read_bytes())["nextRelease"]
    manifest = release_manifest(lock_bytes, tag, commit)
    install = installation(lock)
    content = {LOCK.name: lock_bytes, MANIFEST: encoded(manifest), "install.yaml": install,
               "COMPONENTS.md": component_list(lock, install), "RELEASE_NOTES.md": plan["notes"].encode()}
    content[SUMS] = checksums(content, commit)
    write_assets(content)


def stable(tag, commit):
    """Promote the highest numbered RC for this version using its published asset bytes."""
    tags = run("git", "tag", "--list", f"{tag}-rc.*").decode().splitlines()
    candidates = [t for t in tags if re.fullmatch(re.escape(tag) + r"-rc\.[1-9][0-9]*", t)]
    require(candidates, f"No candidate for {tag}")
    # Choose the RC across all commits first. Choosing only among tags at
    # this commit would allow promotion of an older RC after a newer one shipped.
    rc = max(candidates, key=lambda t: int(t.rsplit(".", 1)[1]))
    require(run("git", "rev-parse", f"{rc}^{{commit}}").decode().strip() == commit,
            f"{rc} points to a different source commit")
    release = json.loads(run("gh", "release", "view", rc, "--json", "isDraft,isPrerelease,assets"))
    require(not release["isDraft"] and release["isPrerelease"], f"{rc} must be a published prerelease")
    assets = {a["name"]: a["digest"] for a in release["assets"]}
    require(assets.keys() == FILES | {SUMS} and len(assets) == len(release["assets"]),
            f"Unexpected candidate asset set for {rc}")
    with tempfile.TemporaryDirectory() as tmp:
        run("gh", "release", "download", rc, "--dir", tmp)
        content = {name: (Path(tmp) / name).read_bytes() for name in assets}
    require(all(digest(content[n]) == d for n, d in assets.items()), "Candidate asset digest differs")
    # GitHub reports a digest for each uploaded file. The candidate's own
    # checksum file also names the source commit. Its lock must match the
    # reviewed checkout before the downloaded bytes can ship as stable.
    sums = content.pop(SUMS)
    require(sums == checksums(content, commit), "Candidate checksums or source commit differ")
    require(LOCK.read_bytes() == content[LOCK.name], "Candidate and reviewed lock differ")
    lock = json.loads(content[LOCK.name])
    manifest = json.loads(content[MANIFEST])
    require(manifest["candidate"] == rc and manifest["sourceRevision"] == commit
            and manifest["lockDigest"] == digest(content[LOCK.name])
            and all(manifest[key] == value for key, value in lock.items()),
            "Candidate manifest and reviewed lock differ")
    verify_lock(lock)
    write_assets({**content, SUMS: sums})
    with Path(os.environ["GITHUB_ENV"]).open("a", encoding="utf-8") as env:
        env.write(f"CANDIDATE_TAG={rc}\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="mode", required=True)
    cap = commands.add_parser("capture", help="capture and verify a component pin or bootstrap an absent lock")
    cap.add_argument("--component")
    cap.add_argument("--version")
    for action in ("verify", "candidate", "stable"):
        commands.add_parser(action)
    args = parser.parse_args()
    try:
        if args.mode == "capture":
            capture(args.component, args.version)
        elif args.mode == "verify":
            verify_lock(json.loads(LOCK.read_bytes()))
        else:
            commit = os.environ["GITHUB_SHA"]
            version = os.environ["EXPECTED_VERSION"]
            require(re.fullmatch(SHA, commit), "Expected full distribution source SHA")
            suffix = r"-rc\.[1-9][0-9]*" if args.mode == "candidate" else ""
            require(re.fullmatch(VERSION + suffix, version), f"Invalid {args.mode} version")
            (candidate if args.mode == "candidate" else stable)("v" + version, commit)
    except (ValueError, KeyError, OSError, subprocess.CalledProcessError) as error:
        raise SystemExit(str(error)) from error
