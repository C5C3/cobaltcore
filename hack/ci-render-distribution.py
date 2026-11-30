#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
# SPDX-License-Identifier: Apache-2.0

"""Render the Flux inventory using the Helm charts pinned by OCI digest.

Catch corrupt chart layers and Helm rendering errors before publication.
"""

import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile

# OpenBao requires Kubernetes 1.33. Render for this API level, independent of
# the Helm binary's default. This render does not certify cluster compatibility.
RENDER_KUBE_VERSION = "1.33.0"
CHART_LAYER = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"


def check_install(inventory):
    objects = json.loads(inventory.read_bytes())["items"]
    sources = {(obj["metadata"]["namespace"], obj["metadata"]["name"]): obj["spec"]
               for obj in objects if obj["kind"] == "OCIRepository"}
    releases = {}
    for obj in objects:
        if obj["kind"] == "HelmRelease":
            spec = obj["spec"]
            source = spec["chartRef"]
            key = (source.get("namespace", obj["metadata"]["namespace"]), source["name"])
            if key not in sources or key in releases or source["kind"] != "OCIRepository":
                raise ValueError(f"missing or ambiguous chart source: {key}")
            releases[key] = obj

    if not sources:
        raise ValueError("installation contains no OCI chart sources")
    with tempfile.TemporaryDirectory() as tmp:
        chart = Path(tmp) / "chart.tgz"
        for key, spec in sources.items():
            _, name = key
            repository = spec["url"].removeprefix("oci://")
            ref = f'{repository}@{spec["ref"]["digest"]}'
            manifest = json.loads(subprocess.check_output(["crane", "manifest", ref]))
            layer, = [item for item in manifest["layers"] if item["mediaType"] == CHART_LAYER]
            with chart.open("wb") as output:
                subprocess.run(["crane", "blob", f'{repository}@{layer["digest"]}'],
                               stdout=output, check=True)
            if "sha256:" + hashlib.sha256(chart.read_bytes()).hexdigest() != layer["digest"]:
                raise ValueError(f"incorrect chart bytes for {ref}")
            release = releases.get(key)
            if release:
                metadata = release["metadata"]
                settings = release["spec"]
                values = settings.get("values", {})
                helm_name = settings.get("releaseName", metadata["name"])
                namespace = settings.get("targetNamespace", metadata["namespace"])
            elif name == "target-cluster-access":
                # This chart installs on each target cluster. Supply a sample
                # placement namespace to exercise its templates in CI.
                values = {"namespaces": ["distribution-test"]}
                helm_name, namespace = name, "default"
            else:
                raise ValueError(f"no HelmRelease for {ref}")
            rendered = subprocess.check_output(
                ["helm", "template", helm_name, str(chart), "--include-crds",
                 "--namespace", namespace, "--kube-version", RENDER_KUBE_VERSION, "--values", "-"],
                input=json.dumps(values).encode(),
            )
            if not rendered.strip():
                raise ValueError(f"empty Helm render for {ref}")
            if name != "target-cluster-access":
                image = values["image"]
                # Our charts render repository:tag@digest. OpenBao renders
                # repository@digest and passes helper images to its manager via env.
                tag = "" if name == "openbao-operator" else ":" + image["tag"]
                expected = f'{image["repository"]}{tag}@{image["digest"]}'
                containers = subprocess.check_output(
                    ["yq", "-o=json", "-I=0", "--no-doc", 'select(.kind == "Deployment") | '
                     '.spec.template.spec.containers[] | select(.name == "manager")', "-"],
                    input=rendered,
                ).splitlines()
                managers = [json.loads(line) for line in containers]
                if not managers or any(container["image"] != expected for container in managers):
                    raise ValueError(f"{name} did not render the locked manager image {expected}")
                if name == "openbao-operator":
                    for key, helper_ref in values["helperImages"].items():
                        env = f"OPERATOR_{key.upper()}_IMAGE"
                        refs = {item.get("value") for manager in managers
                                for item in manager.get("env", []) if item["name"] == env}
                        if refs != {helper_ref}:
                            raise ValueError(f"{name} rendered {env}={refs}, expected {helper_ref}")
            print(f"Rendered {helm_name} from {ref}")


if __name__ == "__main__":
    check_install(Path(sys.argv[1]))
