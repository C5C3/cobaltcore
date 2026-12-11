#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-kolla-deploy.sh, which deploys a Kolla-Ansible Keystone into
# the target container of the brownfield Kolla leg (#1951) and measures it:
#   - an argument exits 2 before any docker call;
#   - the target is built from the pinned base image with the packages of
#     the pinned archive snapshot, its mounts turn shared before
#     Kolla-Ansible runs, its image carries the ping that
#     Kolla-Ansible's VIP precheck starts, and its Docker unpacks images on
#     its volume;
#   - Kolla-Ansible and its collections come from the pin files, which pin
#     every input to one version, and install-deps never runs;
#   - globals.yml turns the NTP precheck off, and prechecks
#     --use-test-images, pull, deploy and post-deploy run in that order,
#     never bootstrap-servers or destroy;
#   - kolla-ansible finds ansible-playbook in the venv, the only place pip
#     puts it;
#   - a failed phase is the last line of timings.tsv and ends the run;
#   - the interrupt KILLs the sequence's whole process group once the
#     container appears, and fails, saying so in interrupt.txt, when preparing
#     the target fails or the sequence ends first;
#   - the admin password reaches target.env (mode 600, in a mode 700
#     KOLLA_WORK) and nothing else;
#   - env.txt is one key=value line per fact, unknown for a fact whose
#     command fails.
#
# No test reaches a Docker daemon, a network or the host's /etc: docker is a
# fake that answers for the runner's daemon and, behind
# `exec brownfield-kolla-host`, for the target, every host path sits under
# KOLLA_HOST_ROOT, and sudo, ip, sysctl, apt-get and python3 are tripwires.
#
# Usage: bin/bats tests/unit/hack/ci_kolla_deploy.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_SH="$PROJECT_ROOT/hack/ci-kolla-deploy.sh"
CONSTRAINTS="$PROJECT_ROOT/hack/ci-kolla-constraints.txt"
COLLECTIONS="$PROJECT_ROOT/hack/ci-kolla-collections.yml"
PASSWORD="Zq8sPw0rdFromGenpwd"
TAB="$(printf '\t')"
BASE_IMAGE="ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391"
APT_SNAPSHOT="20261211T000000Z"
# The sh -c that venv_run starts in the target, as the call log shows it.
VENV_RUN='sh -c venv="$1"; cmd="$2"; shift 2; export PATH="${venv}/bin:${PATH}"; exec "${venv}/bin/${cmd}" "$@" venv-run /opt/kolla-venv'

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# docker_rules
# The answers of docker, for the runner's daemon and, behind
# `exec brownfield-kolla-host docker`, for the target's.
docker_rules() {
  stub_on docker '*'
  stub_on docker 'info --format *' --out /var/lib/docker
  stub_on docker 'exec brownfield-kolla-host sed -n *' --out "$PASSWORD"
  stub_on docker 'exec brownfield-kolla-host python3 --version' --out 'Python 3.12.3'
  stub_on docker '*version --format *' --out '27.5.1'
  stub_on docker '*image ls --digests *' --out "quay.io/openstack.kolla/keystone${TAB}2026.1-ubuntu-noble${TAB}sha256:aaa${TAB}1.1GB
quay.io/openstack.kolla/mariadb-server${TAB}2026.1-ubuntu-noble${TAB}sha256:bbb${TAB}600MB
kindest/node${TAB}v1.36.0${TAB}sha256:ccc${TAB}1GB"
  stub_on docker '*volume ls -q --filter label=kolla_managed=true' --out 'mariadb
kolla_logs'
  stub_on docker '*system df -v' --out 'Images space usage:

REPOSITORY   TAG   IMAGE ID   CREATED   SIZE   SHARED SIZE   UNIQUE SIZE   CONTAINERS
kindest/node v1    abc        1 day     1GB    0B            1GB           1

Local Volumes space usage:

VOLUME NAME      LINKS     SIZE
kind-registry    1         3GB
mariadb          1         210MB
kolla_logs       2         1.2MB

Build cache usage: 0B'
  stub_on docker '*ps --filter label=kolla_version *' --out 'mariadb
keystone'
  stub_on docker '*stats --no-stream *' --out "keystone${TAB}120MiB / 31GiB${TAB}0.5%
mariadb${TAB}300MiB / 31GiB${TAB}1.0%"
  stub_on docker '*ps -a --filter name=^mariadb$ *' --out ''
}

setup() {
  ROOT="$BATS_TEST_TMPDIR/root"
  mkdir -p "$ROOT/etc" "$ROOT/proc" "$ROOT/dev"
  printf 'NAME="Ubuntu"\nPRETTY_NAME="Ubuntu 24.04.3 LTS"\n' >"$ROOT/etc/os-release"
  printf 'flags\t\t: fpu vmx sse\nflags\t\t: fpu vmx sse\n' >"$ROOT/proc/cpuinfo"
  export KOLLA_HOST_ROOT="$ROOT"
  export KOLLA_WORK="$BATS_TEST_TMPDIR/work"
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  export KIND_CLUSTER=cobaltcore
  unset KOLLA_INTERRUPT_AT_CONTAINER
  local cmd
  for cmd in kubectl curl sudo ip sysctl apt-get python3 systemctl modprobe kolla-ansible pip; do
    stub_on "$cmd" '*' --rc 97 --err "tripwire: $cmd"
  done
  docker_rules
  stub_on sleep '*'
  stub_on df '-Pk /var/lib/docker' --out 'Filesystem 1024-blocks Used Available Capacity Mounted on
/dev/sda1 200000000 150000000 50000000 75% /'
}

# run_deploy [args…] — Run the script under test with the fakes first on PATH.
run_deploy() {
  run with_stubs bash "$DEPLOY_SH" "$@"
}

# call_line <extended regular expression> — The line number of the first
# call in calls.log that matches, empty when none does.
call_line() {
  grep -nE -- "$1" "$STUB_DIR/calls.log" | sed -n '1s/:.*//p'
}

# kolla_subcommands — The kolla-ansible subcommands run in the target, in
# order.
kolla_subcommands() {
  stub_calls docker | sed -n 's|^exec brownfield-kolla-host sh -c .* venv-run /opt/kolla-venv kolla-ansible \([a-z-]*\).*|\1|p'
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "an argument exits 2 before any docker call" {
  local arg
  for arg in container host vm; do
    run_deploy "$arg"
    assert_eq "'$arg' exits 2" "2" "$status"
    assert_contains "an annotation names the usage" "$output" \
      "::error::hack/ci-kolla-deploy.sh: no argument expected, got '$arg'; usage: hack/ci-kolla-deploy.sh"
    assert_eq "nothing is called" "" "$(stub_calls)"
  done
}

@test "an interrupt name that is no container name exits 2" {
  KOLLA_INTERRUPT_AT_CONTAINER='mariadb$|x' run_deploy
  assert_eq "exits 2" "2" "$status"
  assert_contains "an annotation names the variable" "$output" "KOLLA_INTERRUPT_AT_CONTAINER must be a container name"
  assert_eq "nothing is called" "" "$(stub_calls)"
}

@test "the target is prepared from the pinned base image, its mounts shared before Kolla-Ansible runs" {
  local calls
  run_deploy
  assert_eq "exits 0" "0" "$status"
  calls="$(stub_calls docker)"
  assert_contains "the network leaves the upper half to the VIP" "$calls" \
    "network create --label cobaltcore.brownfield-kolla=true --subnet 198.18.0.0/24 --ip-range 198.18.0.0/25 brownfield-kolla"
  assert_contains "the image is built with the label from the pinned base image and snapshot" "$calls" \
    "build --label cobaltcore.brownfield-kolla=true --build-arg BASE_IMAGE=$BASE_IMAGE --build-arg APT_SNAPSHOT=$APT_SNAPSHOT -t cobaltcore/brownfield-kolla-host:local -"
  assert_contains "the container runs systemd, privileged, at 198.18.0.10" "$calls" \
    "run -d --name brownfield-kolla-host --hostname brownfield-kolla-host --label cobaltcore.brownfield-kolla=true --privileged --network brownfield-kolla --ip 198.18.0.10 -v brownfield-kolla-docker:/var/lib/docker -v /lib/modules:/lib/modules:ro --tmpfs /run --tmpfs /run/lock cobaltcore/brownfield-kolla-host:local /sbin/init"
  assert_before "the kind node joins after the container's Docker answers" \
    "$(call_line '^docker exec brownfield-kolla-host docker info$')" \
    "$(call_line '^docker network connect brownfield-kolla cobaltcore-control-plane$')"
  # kolla_toolbox binds /run/:/run/:shared, which Docker refuses on a mount
  # that is not shared.
  assert_before "the container's mounts turn shared after its Docker answers" \
    "$(call_line '^docker exec brownfield-kolla-host docker info$')" \
    "$(call_line '^docker exec brownfield-kolla-host mount --make-rshared /$')"
  assert_before "and before Kolla-Ansible runs" \
    "$(call_line '^docker exec brownfield-kolla-host mount --make-rshared /$')" \
    "$(call_line '^docker exec brownfield-kolla-host sh -c ')"
}

@test "the four subcommands run in order in the target, never bootstrap-servers or destroy" {
  local calls
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "the sequence" "prechecks
pull
deploy
post-deploy" "$(kolla_subcommands)"
  calls="$(stub_calls docker)"
  assert_contains "prechecks accepts the test images, with the inventory and the venv's Python" "$calls" \
    "exec brownfield-kolla-host $VENV_RUN kolla-ansible prechecks --use-test-images -i /opt/kolla-venv/share/kolla-ansible/ansible/inventory/all-in-one -e ansible_python_interpreter=/opt/kolla-venv/bin/python3"
  assert_not_contains "no configdir: /etc/kolla is the default" "$calls" "--configdir"
  assert_not_contains "no bootstrap-servers" "$calls" "bootstrap-servers"
  assert_not_contains "no destroy" "$calls" "destroy"
  assert_eq "every phase is timed, in order" "prepare-target
install-kolla-ansible
prechecks
pull
deploy
post-deploy" "$(cut -f1 "$KOLLA_OUT/timings.tsv")"
  assert_eq "with whole seconds" "6" "$(grep -c "${TAB}[0-9][0-9]*\$" "$KOLLA_OUT/timings.tsv")"
}

@test "Kolla-Ansible and its collections come from the pin files, and install-deps never runs" {
  local calls
  run_deploy
  assert_eq "exits 0" "0" "$status"
  calls="$(stub_calls docker)"
  assert_contains "the constraints go into the target" "$calls" \
    "cp $CONSTRAINTS brownfield-kolla-host:/opt/brownfield-kolla/constraints.txt"
  assert_contains "and so do the collections" "$calls" \
    "cp $COLLECTIONS brownfield-kolla-host:/opt/brownfield-kolla/collections.yml"
  assert_contains "pip installs Kolla-Ansible at the pinned commit under the constraints" "$calls" \
    "exec brownfield-kolla-host /opt/kolla-venv/bin/pip install --quiet --constraint /opt/brownfield-kolla/constraints.txt kolla-ansible @ git+https://opendev.org/openstack/kolla-ansible@6b50dc55ab9667d0297f07b2f18c2a88a877f146 docker"
  assert_contains "ansible-galaxy installs the pinned collections" "$calls" \
    "exec brownfield-kolla-host $VENV_RUN ansible-galaxy collection install --requirements-file /opt/brownfield-kolla/collections.yml"
  assert_before "the constraints are in place before pip runs" \
    "$(call_line '^docker cp .*/ci-kolla-constraints.txt ')" "$(call_line '^docker exec brownfield-kolla-host /opt/kolla-venv/bin/pip install ')"
  assert_before "the collections are in place before ansible-galaxy runs" \
    "$(call_line '^docker cp .*/ci-kolla-collections.yml ')" "$(call_line ' ansible-galaxy collection install ')"
  assert_not_contains "install-deps never runs" "$calls" "install-deps"
}

@test "the pin files pin every input to one version" {
  local loose
  loose="$(grep -vE '^(#|$)' "$CONSTRAINTS" | grep -vE '^[A-Za-z0-9_.-]+==[0-9][A-Za-z0-9.]*$' || true)"
  assert_eq "every constraint is name==version" "" "$loose"
  assert_contains "ansible-core is among them" "$(cat "$CONSTRAINTS")" "ansible-core=="
  loose="$(awk '$1 == "version:" { print $2 }' "$COLLECTIONS" | grep -vE '^([0-9]+\.[0-9]+\.[0-9]+|[0-9a-f]{40})$' || true)"
  assert_eq "every collection has one version or one commit" "" "$loose"
  assert_eq "each of the nine collections has a version" "9" "$(grep -c '^    version: ' "$COLLECTIONS")"
  assert_contains "openstack.kolla is a commit of its git repository" "$(cat "$COLLECTIONS")" \
    "  - name: https://opendev.org/openstack/ansible-collection-kolla
    type: git
    version: "
}

@test "kolla-ansible finds ansible-playbook in the venv" {
  # Kolla-Ansible starts ansible-playbook by name. Without the venv's bin on
  # PATH, it fails with "No such file or directory: 'ansible-playbook'".
  local venv="$BATS_TEST_TMPDIR/venv" tool
  mkdir -p "$venv/bin"
  printf '#!/bin/sh\nprintf "%%s %%s\\n" "$1" "$(command -v ansible-playbook)" >>"%s"\n' \
    "$BATS_TEST_TMPDIR/tools" >"$venv/bin/kolla-ansible"
  printf '#!/bin/sh\nprintf "ansible-galaxy %%s\\n" "$0" >>"%s"\n' "$BATS_TEST_TMPDIR/tools" >"$venv/bin/ansible-galaxy"
  printf '#!/bin/sh\nexit 0\n' >"$venv/bin/ansible-playbook"
  for tool in kolla-ansible ansible-galaxy ansible-playbook; do chmod +x "$venv/bin/$tool"; done
  # The fake target runs the sh -c of the script here, against this venv.
  stub_on docker 'exec brownfield-kolla-host sh -c *' --exec "run=\"\$5\"; shift 7; sh -c \"\$run\" venv-run '$venv' \"\$@\""
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "ansible-galaxy runs from the venv, and each subcommand finds ansible-playbook there" \
    "ansible-galaxy $venv/bin/ansible-galaxy
prechecks $venv/bin/ansible-playbook
pull $venv/bin/ansible-playbook
deploy $venv/bin/ansible-playbook
post-deploy $venv/bin/ansible-playbook" "$(cat "$BATS_TEST_TMPDIR/tools")"
}

@test "globals.yml turns the NTP precheck off and goes into the target" {
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "globals.yml" "$(printf '%s\n' '---' \
    'kolla_base_distro: "ubuntu"' \
    'openstack_release: "2026.1"' \
    'network_interface: "eth0"' \
    'kolla_internal_vip_address: "198.18.0.250"' \
    'enable_openstack_core: "no"' \
    'enable_keystone: "yes"' \
    'enable_rabbitmq: "no"' \
    'enable_fluentd: "no"' \
    'prechecks_enable_host_ntp_checks: "no"')" "$(cat "$KOLLA_WORK/globals.yml")"
  assert_contains "it is copied into the container" "$(stub_calls docker)" \
    "cp $KOLLA_WORK/globals.yml brownfield-kolla-host:/etc/kolla/globals.yml"
}

@test "the target's packages come from the pinned archive snapshot" {
  local dockerfile image_stage
  stub_on docker 'build *' --exec 'cat >"$STUB_DIR/state/Dockerfile"'
  run_deploy
  assert_eq "exits 0" "0" "$status"
  dockerfile="$(cat "$STUB_DIR/state/Dockerfile")"
  image_stage="$(sed -n '/^FROM \${BASE_IMAGE}$/,$p' <<<"$dockerfile")"
  assert_contains "the image's lists come from the snapshot" "$image_stage" \
    'RUN apt-get update --snapshot "${APT_SNAPSHOT}"'
  assert_contains "and so do its packages" "$image_stage" \
    'apt-get install -y --no-install-recommends \
      --snapshot "${APT_SNAPSHOT}"'
  # Each command of the image's RUN on a line of its own, continuations joined.
  assert_eq "no apt-get of the image runs without the snapshot" "" \
    "$(awk '{ if (sub(/\\$/, "")) { line = line $0; next } print line $0; line = "" }' <<<"$image_stage" |
      awk '{ n = split($0, cmd, /&&/); for (i = 1; i <= n; i++) print cmd[i] }' |
      grep -E 'apt-get (update|install)' | grep -v -- '--snapshot' || true)"
  assert_contains "the CA bundle of the stage certs reaches the snapshot over HTTPS" "$image_stage" \
    "COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt"
  assert_contains "and is replaced by the snapshot's ca-certificates" "$image_stage" " ca-certificates \\"
  assert_contains "env.txt records the snapshot" "$(cat "$KOLLA_OUT/env.txt")" "apt_snapshot=$APT_SNAPSHOT"
}

@test "the target's image installs ping for the VIP precheck" {
  # Kolla-Ansible's loadbalancer precheck runs `ping -c 3 <VIP>` on the
  # target. ubuntu:24.04 has no ping, so without iputils-ping prechecks
  # fails with "No such file or directory: b'ping'".
  stub_on docker 'build *' --exec 'cat >"$STUB_DIR/state/Dockerfile"'
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "apt-get installs iputils-ping" "1" \
    "$(tr -s ' \\' '\n\n' <"$STUB_DIR/state/Dockerfile" | grep -cx iputils-ping)"
}

@test "the target's Docker unpacks images on its volume, not on overlayfs" {
  # Docker 29's containerd image store unpacks layers under
  # /var/lib/containerd, on the container's overlayfs, which refuses the
  # whiteout files in Kolla's images: pull fails with "failed to convert
  # whiteout file ... operation not permitted". The overlay2 store keeps
  # them under /var/lib/docker, the volume.
  stub_on docker 'build *' --exec 'cat >"$STUB_DIR/state/Dockerfile"'
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_contains "daemon.json turns the containerd image store off" \
    "$(cat "$STUB_DIR/state/Dockerfile")" \
    "echo '{\"features\": {\"containerd-snapshotter\": false}}' >/etc/docker/daemon.json"
  assert_contains "the volume holds /var/lib/docker" "$(stub_calls docker)" \
    "-v brownfield-kolla-docker:/var/lib/docker "
}

@test "a target whose Docker never answers fails prepare-target after 60 tries" {
  stub_on docker 'exec brownfield-kolla-host docker info' --rc 1
  run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_contains "an annotation says so" "$output" "did not answer within 120 seconds"
  assert_eq "60 tries" "60" "$(stub_calls_matching '^docker exec brownfield-kolla-host docker info$' | grep -c .)"
  assert_eq "the phase failed" "prepare-target${TAB}failed" "$(tail -n 1 "$KOLLA_OUT/timings.tsv")"
}

@test "a command that fails inside a phase ends the phase there" {
  # Bash drops errexit in a function called in a condition; the phase must
  # stop at the failed command all the same.
  stub_on docker 'network create *' --rc 1 --err 'Error response from daemon: Pool overlaps with other one on this address space'
  run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_eq "the phase failed" "prepare-target${TAB}failed" "$(tail -n 1 "$KOLLA_OUT/timings.tsv")"
  assert_eq "nothing after the failed command runs" "" "$(stub_calls_matching '^docker (build|volume create|run) ')"
}

@test "a failed deploy is the last line of timings.tsv, and post-deploy never runs" {
  stub_on docker 'exec brownfield-kolla-host sh -c * kolla-ansible deploy *' --rc 2 \
    --err 'TASK [mariadb : Check MariaDB service port liveness] failed'
  run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_eq "deploy failed is the last line" "deploy${TAB}failed" "$(tail -n 1 "$KOLLA_OUT/timings.tsv")"
  assert_contains "an annotation names the phase" "$output" "::error::hack/ci-kolla-deploy.sh: phase deploy failed (exit 2)"
  assert_eq "post-deploy never runs" "" "$(stub_calls_matching 'post-deploy')"
}

# deploy_until_killed
# Fakes a deploy that marks state/deploying, then writes state/survived unless
# a KILL ends it first, and a poll that finds mariadb once deploy runs. The
# first poll fails, as one before the target's Docker answers does.
deploy_until_killed() {
  local poll='exec brownfield-kolla-host docker ps -a --filter name=^mariadb$ *'
  stub_on docker 'exec brownfield-kolla-host sh -c * kolla-ansible deploy *' \
    --exec ': >"$STUB_DIR/state/deploying"; /bin/sleep 5; : >"$STUB_DIR/state/survived"'
  stub_on docker "$poll" --exec '[ ! -f "$STUB_DIR/state/deploying" ] || echo mariadb'
  stub_on docker "$poll" --rc 1 --err 'Cannot connect to the Docker daemon' --times 1
}

@test "the interrupt KILLs the whole process group in deploy and writes interrupt.txt alone" {
  deploy_until_killed
  KOLLA_INTERRUPT_AT_CONTAINER=mariadb run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_file_exists "$STUB_DIR/state/deploying"
  # A KILL of the subshell alone would leave the docker exec of deploy running.
  assert_file_not_exists "$STUB_DIR/state/survived"
  assert_starts_with "interrupt.txt names the container" "$(cat "$KOLLA_OUT/interrupt.txt")" "interrupted at mariadb after "
  assert_eq "in one line" "1" "$(grep -c . "$KOLLA_OUT/interrupt.txt")"
  assert_contains "the line is in the log" "$output" "interrupted at mariadb after "
  assert_eq "interrupt.txt is the only file" "interrupt.txt" "$(ls "$KOLLA_OUT")"
  assert_eq "post-deploy never runs" "" "$(stub_calls_matching 'post-deploy')"
  assert_gte "the failed poll did not end the wait, which goes through the target's Docker" \
    "$(stub_calls_matching '^docker exec brownfield-kolla-host docker ps -a --filter name=\^mariadb\$' | grep -c .)" 2
}

@test "the interrupt fails when the sequence ends before the container appears" {
  KOLLA_INTERRUPT_AT_CONTAINER=mariadb run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_contains "an annotation says so" "$output" \
    "::error::hack/ci-kolla-deploy.sh: the sequence ended (exit 0) before a container mariadb appeared"
  assert_starts_with "interrupt.txt says so" "$(cat "$KOLLA_OUT/interrupt.txt")" "sequence ended (exit 0) before mariadb after "
  assert_file_not_exists "$KOLLA_OUT/timings.tsv"
}

@test "a phase that fails before the interrupt leaves its exit in interrupt.txt" {
  stub_on docker 'exec brownfield-kolla-host sh -c * kolla-ansible prechecks *' --rc 2 \
    --err 'TASK [prechecks : Checking free port for MariaDB] failed'
  KOLLA_INTERRUPT_AT_CONTAINER=mariadb run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_starts_with "interrupt.txt names the exit" "$(cat "$KOLLA_OUT/interrupt.txt")" \
    "sequence ended (exit 2) before mariadb after "
  assert_eq "interrupt.txt is the only file" "interrupt.txt" "$(ls "$KOLLA_OUT")"
}

@test "a prepare-target that fails before the interrupt leaves its exit in interrupt.txt" {
  stub_on docker 'network create *' --rc 1 --err 'Error response from daemon: network with name brownfield-kolla already exists'
  KOLLA_INTERRUPT_AT_CONTAINER=mariadb run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_contains "an annotation names the phase" "$output" \
    "::error::hack/ci-kolla-deploy.sh: phase prepare-target failed (exit 1)"
  assert_eq "interrupt.txt names the phase and the exit" "prepare-target failed (exit 1) before mariadb" \
    "$(cat "$KOLLA_OUT/interrupt.txt")"
  assert_eq "interrupt.txt is the only file" "interrupt.txt" "$(ls "$KOLLA_OUT")"
  assert_eq "the sequence never starts" "" "$(stub_calls_matching '^docker exec brownfield-kolla-host sh -c ')"
}

@test "the admin password reaches target.env alone, masked in the log" {
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "target.env holds the three keys" "KOLLA_API_ADDRESS=198.18.0.10
KOLLA_VIP=198.18.0.250
KOLLA_ADMIN_PASSWORD=$PASSWORD" "$(cat "$KOLLA_WORK/target.env")"
  assert_eq "target.env is mode 600" "600" "$(stat -c %a "$KOLLA_WORK/target.env" 2>/dev/null || stat -f %Lp "$KOLLA_WORK/target.env")"
  assert_eq "KOLLA_WORK is mode 700" "700" \
    "$(stat -c %a "$KOLLA_WORK" 2>/dev/null || stat -f %Lp "$KOLLA_WORK")"
  assert_contains "the password is read inside the container" "$(stub_calls docker)" \
    "exec brownfield-kolla-host sed -n s/^keystone_admin_password:[[:space:]]*//p /etc/kolla/passwords.yml"
  assert_contains "the log masks it" "$output" "::add-mask::$PASSWORD"
  assert_eq "no faked call carries it" "" "$(grep -rlF "$PASSWORD" "$STUB_DIR/calls" "$STUB_DIR/calls.log" || true)"
  assert_eq "KOLLA_OUT carries no secret file" "" \
    "$(cd "$KOLLA_OUT" && ls passwords.yml target.env clouds.yaml admin-openrc.sh 2>/dev/null || true)"
  assert_eq "and no file of it holds the password" "" "$(grep -rlF "$PASSWORD" "$KOLLA_OUT" || true)"
}

@test "a passwords.yml without keystone_admin_password fails install-kolla-ansible" {
  stub_on docker 'exec brownfield-kolla-host sed -n *' --out ''
  run_deploy
  assert_eq "exits 1" "1" "$status"
  assert_contains "an annotation says so" "$output" "passwords.yml holds no keystone_admin_password"
  assert_eq "the phase failed" "install-kolla-ansible${TAB}failed" "$(tail -n 1 "$KOLLA_OUT/timings.tsv")"
  assert_file_not_exists "$KOLLA_WORK/target.env"
}

@test "the measurements of a deployed target" {
  local env
  touch "$ROOT/dev/kvm"
  RUNNER_NAME=runner-005 run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_eq "images.tsv holds the Kolla images alone" "quay.io/openstack.kolla/keystone${TAB}2026.1-ubuntu-noble${TAB}sha256:aaa${TAB}1.1GB
quay.io/openstack.kolla/mariadb-server${TAB}2026.1-ubuntu-noble${TAB}sha256:bbb${TAB}600MB" "$(cat "$KOLLA_OUT/images.tsv")"
  assert_eq "volumes.tsv holds the kolla_managed volumes" "mariadb${TAB}210MB
kolla_logs${TAB}1.2MB" "$(cat "$KOLLA_OUT/volumes.tsv")"
  assert_eq "containers.txt is sorted" "keystone
mariadb" "$(cat "$KOLLA_OUT/containers.txt")"
  assert_contains "memory.tsv has one line per container" "$(cat "$KOLLA_OUT/memory.tsv")" "mariadb${TAB}300MiB / 31GiB${TAB}1.0%"
  assert_eq "disk.tsv has its three points" "start${TAB}150000000${TAB}50000000
after-pull${TAB}150000000${TAB}50000000
after-deploy${TAB}150000000${TAB}50000000" "$(cat "$KOLLA_OUT/disk.tsv")"
  env="$(cat "$KOLLA_OUT/env.txt")"
  assert_contains "the runner" "$env" "runner=runner-005"
  assert_contains "the OS" "$env" "os_release=Ubuntu 24.04.3 LTS"
  assert_contains "the kvm device" "$env" "kvm_device=present"
  assert_contains "the virtualisation flags" "$env" "cpu_virt_flags=2"
  assert_contains "the Kolla-Ansible pin" "$env" "kolla_ansible_ref=6b50dc55ab9667d0297f07b2f18c2a88a877f146"
  assert_contains "the base image the target was built from" "$env" "base_image=$BASE_IMAGE"
  assert_contains "the Docker" "$env" "docker_version=27.5.1"
  assert_contains "the Python" "$env" "python_version=3.12.3"
  assert_eq "every line of env.txt is key=value" "" "$(grep -v '=' "$KOLLA_OUT/env.txt")"
}

@test "env.txt records an absent kvm device" {
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_contains "kvm_device is absent" "$(cat "$KOLLA_OUT/env.txt")" "kvm_device=absent"
}

@test "a target fact whose command fails reads unknown on its own key=value line" {
  # The runner's docker printed an empty line before it failed, which left
  # a bare `unknown` line in env.txt.
  stub_on docker '*version --format *' --out-raw $'\n' --rc 1
  # docker version prints this for the server of a daemon that does not
  # answer, and fails: the output of a failed command is no fact.
  stub_on docker 'exec brownfield-kolla-host python3 --version' --out '<no value>' --rc 1
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_contains "the Docker version is unknown" "$(cat "$KOLLA_OUT/env.txt")" "docker_version=unknown"
  assert_contains "the Python version is unknown" "$(cat "$KOLLA_OUT/env.txt")" "python_version=unknown"
  assert_eq "every line of env.txt is key=value" "" "$(grep -v '=' "$KOLLA_OUT/env.txt")"
}

@test "a target fact printed on two lines keeps its first line" {
  stub_on docker 'exec brownfield-kolla-host python3 --version' --out 'Python 3.12.3
Python 2.7.18'
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_contains "the first line is the fact" "$(cat "$KOLLA_OUT/env.txt")" "python_version=3.12.3"
  assert_eq "every line of env.txt is key=value" "" "$(grep -v '=' "$KOLLA_OUT/env.txt")"
}

@test "a measurement that fails is a warning and leaves its file out" {
  stub_on docker '*system df -v' --rc 1 --err 'Error response from daemon: busy'
  run_deploy
  assert_eq "exits 0" "0" "$status"
  assert_contains "a warning names the file" "$output" "::warning::hack/ci-kolla-deploy.sh: volumes.tsv could not be measured"
  assert_file_not_exists "$KOLLA_OUT/volumes.tsv"
  assert_file_exists "$KOLLA_OUT/images.tsv"
}
