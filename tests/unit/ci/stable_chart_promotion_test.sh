#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
# SPDX-License-Identifier: Apache-2.0

# Render every owned chart from digest-pinned fixtures and reject corrupted layers.
# Check that the release job has read-only registry access for stable promotion.
set -euo pipefail
repo=$(cd "$(dirname "$0")/../../.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp"/{deploy/bases,operators/shared/helm,blobs,bin}
cp -R "$repo/operators/shared/helm/operator-library" "$tmp/operators/shared/helm/"
cp -R "$repo/deploy/bases/target-cluster-access" "$tmp/deploy/bases/"
# Render operators already selected for this series. $registered is a yq variable.
# shellcheck disable=SC2016
operator_names=$(yq ea -r 'select(fi == 0).components as $registered |
  select(fi == 1).components | keys | .[] | select($registered[.] != null and . != "target-cluster-access")' \
  "$repo/.github/actions/semantic-release/components.json" "$repo/distribution/components.lock.json")
cd "$tmp"
while IFS= read -r name; do
  [[ -n "$name" ]] || continue
  op=${name%-operator}
  mkdir -p "operators/$op/helm"
  cp -R "$repo/operators/$op/helm/$name" "operators/$op/helm/"
  make -s -f "$repo/Makefile" helm-package OPERATOR="$op" CHART_VERSION=1.2.3 CHART_APP_VERSION=1.2.3
done <<< "$operator_names"
make -s -f "$repo/Makefile" helm-package-target-cluster CHART_VERSION=1.2.3 CHART_APP_VERSION=1.2.3
cat >bin/crane <<'PY'
#!/usr/bin/env python3
import os, sys
from pathlib import Path
digest = sys.argv[2].split("@")[1]
sys.stdout.buffer.write((Path(os.environ["BLOBS"]) / (sys.argv[1] + digest)).read_bytes())
PY
chmod +x bin/crane
export BLOBS="$tmp/blobs" PATH="$tmp/bin:$PATH"
cd "$repo"
PYTHONDONTWRITEBYTECODE=1 python3 - "$tmp" <<'PY'
from hashlib import sha256
import json
from pathlib import Path
import runpy
import sys

tmp = Path(sys.argv[1])
assets = runpy.run_path("hack/ci-distribution-assets.py")
pins = {}
for chart in tmp.glob("*-1.2.3.tgz"):
    name = chart.name.removesuffix("-1.2.3.tgz")
    content = chart.read_bytes()
    layer = "sha256:" + sha256(content).hexdigest()
    manifest = json.dumps({"layers": [{"mediaType": assets["CHART_LAYER"], "digest": layer}]}).encode()
    digest = "sha256:" + sha256(manifest).hexdigest()
    (tmp / "blobs" / ("manifest" + digest)).write_bytes(manifest)
    (tmp / "blobs" / ("blob" + layer)).write_bytes(content)
    pins[name] = {"chart": {"repository": "ghcr.io/c5c3/charts/" + name, "digest": digest}, "version": "1.2.3"}
    if name != "target-cluster-access":
        pins[name]["image"] = {"repository": "ghcr.io/c5c3/" + name, "digest": "sha256:" + "a" * 64}
locked = json.loads(assets["LOCK"].read_bytes())["components"]
assert pins.keys() == assets["inventory"]().keys() & locked.keys()
(tmp / "install.yaml").write_bytes(assets["installation"]({"components": pins, "upstream": {}}))
PY
python3 hack/ci-render-distribution.py "$tmp/install.yaml"
# Tampering with even one layer prevents candidate publication.
for blob in "$tmp"/blobs/blob*; do echo invalid >> "$blob"; done
if python3 hack/ci-render-distribution.py "$tmp/install.yaml" >"$tmp/corrupt.log" 2>&1; then
  echo 'Corrupt Helm layer passed the install check' >&2
  exit 1
fi
grep -Fq "incorrect chart bytes" "$tmp/corrupt.log"
[[ $(yq -r '.jobs.github-release.permissions.packages' .github/workflows/ci.yaml) == read ]]
[[ $(yq -r '.jobs.github-release.needs' .github/workflows/ci.yaml) == candidate-state ]]
[[ $(yq -r '.jobs.merge-operator-images.steps[] | select(.id == "meta") | .with.tags' .github/workflows/ci.yaml) == $'type=sha,format=long\ntype=raw,value=latest,enable={{is_default_branch}}' ]]
