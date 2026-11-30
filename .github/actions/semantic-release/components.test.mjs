// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Uses local fixtures to verify each component can plan and tag releases
// independently and recover its release notes.

import assert from 'node:assert/strict'
import {spawnSync} from 'node:child_process'
import {chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync} from 'node:fs'
import {tmpdir} from 'node:os'
import {dirname, join} from 'node:path'
import {fileURLToPath} from 'node:url'
import test from 'node:test'

const cli = fileURLToPath(new URL('./components.mjs', import.meta.url))
const catalogPath = '.github/actions/semantic-release/components.json'

function fixture(t) {
  const dir = mkdtempSync(join(tmpdir(), 'component-release-test-'))
  t.after(() => rmSync(dir, {recursive: true, force: true}))
  const cwd = join(dir, 'work')
  mkdirSync(cwd)
  const env = {HOME: dir, PATH: dir + ':' + process.env.PATH, GIT_CONFIG_GLOBAL: '/dev/null',
    GITHUB_OUTPUT: join(dir, 'outputs'), GH_STATE: join(dir, 'release-created'), GIT_CONFIG_NOSYSTEM: '1', GIT_ALLOW_PROTOCOL: 'file'}
  function run(file, args) {
    const result = spawnSync(file, args, {cwd, env, encoding: 'utf8'})
    assert.equal(result.status, 0, result.stderr + result.stdout)
    return result.stdout.trim()
  }
  const git = (...args) => run('git', args)
  const entry = (...args) => run(process.execPath, [cli, ...args])
  function failure(...args) {
    const result = spawnSync(process.execPath, [cli, ...args], {cwd, env, encoding: 'utf8'})
    assert.notEqual(result.status, 0, result.stdout)
    return result.stderr
  }
  function github(available) {
    const script = available
      ? 'case "$2" in view) test -f "$GH_STATE/$3";; create) touch "$GH_STATE/$3";; *) exit 2;; esac'
      : 'exit 1'
    writeFileSync(join(dir, 'gh'), '#!/bin/sh\n' + script + '\n')
    chmodSync(join(dir, 'gh'), 0o755)
  }
  function write(path, data) {
    mkdirSync(dirname(join(cwd, path)), {recursive: true})
    writeFileSync(join(cwd, path), data)
  }
  function commit(path, title) {
    write(path, title)
    git('add', path)
    git('commit', '-m', title)
  }
  function plan() {
    writeFileSync(env.GITHUB_OUTPUT, '')
    entry('plan')
    const outputs = Object.fromEntries(readFileSync(env.GITHUB_OUTPUT, 'utf8').trim().split('\n').map(line => {
      const i = line.indexOf('=')
      return [line.slice(0, i), JSON.parse(line.slice(i + 1))]
    }))
    return outputs
  }
  function pins(name, version, revision = git('rev-parse', 'HEAD')) {
    const digest = 'sha256:' + 'a'.repeat(64)
    write(name + '.pins.json', JSON.stringify({version,
      chart: {repository: 'ghcr.io/c5c3/charts/' + name, revision, digest},
      image: {repository: 'ghcr.io/c5c3/' + name, revision, digest}}))
  }

  git('init', '-b', 'main')
  git('config', 'user.name', 'Release Fixture')
  git('config', 'user.email', 'fixture@example.invalid')
  git('init', '--bare', join(dir, 'origin'))
  git('remote', 'add', 'origin', join(dir, 'origin'))
  mkdirSync(env.GH_STATE)
  github(true)
  return {cwd, git, entry, write, commit, plan, pins, failure, github}
}

test('validate registered modules, charts and adopted starting versions in the repository catalog', () => {
  const catalog = JSON.parse(readFileSync(catalogPath))
  const result = spawnSync(process.execPath, [cli, 'inventory'], {encoding: 'utf8'})
  assert.equal(result.status, 0, result.stderr)
  assert.deepEqual(JSON.parse(result.stdout), Object.keys(catalog.components).sort())
  const adopted = JSON.parse(readFileSync('releases/component-adoption.json'))
  for (const [name, settings] of Object.entries(catalog.components)) {
    if (Object.hasOwn(adopted, name)) assert.equal(settings.initialVersion, adopted[name].version, name)
  }
})

test('plan, record and recover releases for registered components', t => {
  const {cwd, git, entry, write, commit, plan, pins, failure, github} = fixture(t)
  const names = ['c5c3-operator', 'keystone-operator', 'neutron-operator', 'nova-operator', 'ovn-operator', 'target-cluster-access']
  const catalog = {defaultInitialVersion: '1.0.0', components: Object.fromEntries(names.map(name => [name, {}]))}
  write(catalogPath, JSON.stringify(catalog))
  for (const name of names) {
    if (name === 'target-cluster-access') {
      write('deploy/bases/' + name + '/Chart.yaml', 'name: ' + name + '\n')
    } else {
      const op = 'operators/' + name.slice(0, -9)
      write(op + '/helm/' + name + '/Chart.yaml', 'name: ' + name + '\n')
      const dependency = ['c5c3-operator', 'neutron-operator'].includes(name)
        ? 'replace github.com/c5c3/cobaltcore/operators/ovn => ../ovn\n'
        : ''
      write(op + '/go.mod', 'module github.com/c5c3/cobaltcore/' + op + '\n' + dependency)
    }
  }
  git('add', '.')
  git('commit', '-m', 'chore: test baseline')
  for (const name of names) git('tag', name + '-v0.5.0')
  git('push', '--tags', 'origin', 'main')
  commit('operators/keystone/controller.go', 'fix(keystone): repair controller')
  commit('docs/readme.md', 'feat(docs): unrelated feature')
  const first = plan()
  assert.deepEqual(first.planned.map(({component, version}) => [component, version]), [['keystone-operator', '0.5.1']])
  assert.equal(first.builds.length, 2)
  const notes = readFileSync(join(cwd, 'keystone-operator.notes.md'), 'utf8')
  assert.match(notes, /repair controller/)
  assert.doesNotMatch(notes, /unrelated feature/)
  assert.deepEqual(plan(), first)
  assert.match(failure('record', 'keystone-operator', '0.5.2'), /Component release plan changed/)
  assert.equal(git('tag', '--list', 'keystone-operator-v0.5.2'), '')

  const revision = git('rev-parse', 'HEAD')
  pins('keystone-operator', '0.5.1', revision)
  // A failed GitHub release upload leaves the annotated tag recoverable.
  github(false)
  failure('record', 'keystone-operator', '0.5.1')
  assert.equal(git('rev-parse', 'keystone-operator-v0.5.1^{commit}'), git('rev-parse', 'HEAD'))
  assert.match(git('for-each-ref', '--format=%(contents)', 'refs/tags/keystone-operator-v0.5.1'), /repair controller/)
  assert.match(git('ls-remote', 'origin', 'refs/tags/keystone-operator-v0.5.1'), /keystone-operator-v0.5.1/)
  github(true)
  entry('restore-notes')
  assert.ok(existsSync(join(cwd, '..', 'release-created', 'keystone-operator-v0.5.1')))
  entry('record', 'keystone-operator', '0.5.1')
  assert.equal(plan().planned.length, 0)

  commit('operators/ovn/api/types.go', 'feat(ovn)!: change versioned API')
  const sibling = plan()
  assert.deepEqual(sibling.planned.map(({component, version}) => [component, version]), [
    ['c5c3-operator', '1.0.0'], ['neutron-operator', '1.0.0'], ['ovn-operator', '1.0.0']])
  commit('internal/common/retry.go', 'feat(common): shared retry')
  commit('deploy/bases/target-cluster-access/templates/rbac.yaml', 'perf(target): reduce requests')
  const shared = plan()
  assert.deepEqual(shared.planned.map(row => row.component), names)
  assert.equal(shared.builds.length, 2 * (names.length - 1))
  assert.equal(shared.planned.find(row => row.component === 'target-cluster-access').version, '0.5.1')
  assert.equal(shared.planned.find(row => row.component === 'keystone-operator').version, '0.6.0')
  assert.match(readFileSync(join(cwd, 'nova-operator.notes.md'), 'utf8'), /shared retry/)
  assert.doesNotMatch(readFileSync(join(cwd, 'nova-operator.notes.md'), 'utf8'), /change versioned API/)
})

test('register new components and publish their configured first versions', t => {
  const {cwd, git, entry, write, commit, plan, pins, failure} = fixture(t)
  const catalog = {defaultInitialVersion: '1.0.0', components: {'target-cluster-access': {}}}
  write(catalogPath, JSON.stringify(catalog))
  write('deploy/bases/target-cluster-access/Chart.yaml', 'name: target-cluster-access\n')
  git('add', '.')
  git('commit', '-m', 'chore: seed the catalog')
  commit('internal/common/retry.go', 'feat: shared retry before any operators exist')
  for (const [name, title] of [
    ['defaulted', 'feat: add the defaulted operator'],
    ['overridden', 'feat: add the overridden operator'],
    ['draft', 'chore: scaffold the draft operator'],
  ]) {
    const dependency = name === 'overridden'
      ? 'replace github.com/c5c3/cobaltcore/operators/service-api => ../service-api\n'
      : ''
    write(`operators/${name}/go.mod`, 'module example.invalid/' + name + '\n' + dependency)
    write(`operators/${name}/helm/${name}-operator/Chart.yaml`, 'name: ' + name + '-operator\n')
    git('add', 'operators/' + name)
    git('commit', '-m', title)
  }
  commit('operators/service-api/go.mod', 'feat: scaffold an unregistered module without a chart')
  assert.deepEqual(JSON.parse(entry('inventory')), ['target-cluster-access'])
  assert.deepEqual(plan(), {planned: [], builds: []})

  catalog.components['defaulted-operator'] = {}
  catalog.components['overridden-operator'] = {initialVersion: '0.4.2'}
  catalog.components['draft-operator'] = {}
  write(catalogPath, JSON.stringify(catalog))
  git('add', catalogPath)
  git('commit', '-m', 'feat: register three operators')
  const initial = plan()
  assert.deepEqual(initial.planned.map(({component, version}) => [component, version]), [
    ['defaulted-operator', '1.0.0'], ['overridden-operator', '0.4.2'],
  ])
  assert.deepEqual(initial.builds.map(row => row.component), [
    'defaulted-operator', 'defaulted-operator', 'overridden-operator', 'overridden-operator',
  ])
  const firstTag = 'overridden-operator-v0.4.2'
  assert.equal(git('tag', '--list', 'overridden-operator-v*'), '')
  assert.match(readFileSync(join(cwd, 'overridden-operator.notes.md'), 'utf8'), /0\.4\.2/)
  assert.doesNotMatch(readFileSync(join(cwd, 'overridden-operator.notes.md'), 'utf8'), /shared retry/)
  assert.match(failure('record', 'overridden-operator', '1.0.0'), /Component release plan changed/)
  pins('overridden-operator', '0.4.2')
  entry('record', 'overridden-operator', '0.4.2')
  entry('record', 'overridden-operator', '0.4.2')
  assert.equal(git('rev-parse', firstTag + '^{commit}'), git('rev-parse', 'HEAD'))
  assert.equal(git('ls-remote', '--tags', '--refs', 'origin', 'overridden-operator-v*').split('\t')[1],
    'refs/tags/' + firstTag)
  assert.match(git('for-each-ref', '--format=%(contents)', 'refs/tags/' + firstTag), /0\.4\.2/)
  commit('operators/service-api/api/types.go', 'fix: repair a sibling API consumed by the overridden operator')
  catalog.components['overridden-operator'].initialVersion = '2.0.0'
  catalog.defaultInitialVersion = '0.2.0'
  write(catalogPath, JSON.stringify(catalog))
  git('add', catalogPath)
  git('commit', '-m', 'chore: change starting versions')
  const next = plan()
  assert.deepEqual(next.planned.map(({component, version}) => [component, version]), [
    ['defaulted-operator', '0.2.0'], ['overridden-operator', '0.4.3'],
  ])
})

test('reject invalid versions and missing or mismatched declared components', t => {
  const {write, entry, failure} = fixture(t)
  const catalog = {defaultInitialVersion: '1.0.0', components: {'example-operator': {}, 'target-cluster-access': {}}}
  const chart = 'operators/example/helm/example-operator/Chart.yaml'
  write('deploy/bases/target-cluster-access/Chart.yaml', 'name: target-cluster-access\n')
  write(catalogPath, JSON.stringify(catalog))
  write(chart, 'name: example-operator\n')
  assert.match(failure('inventory'), /example/)
  write('operators/example/go.mod', 'module example.invalid/example\n')
  write(chart, 'name: something-else\n')
  assert.match(failure('inventory'), /example/)
  write(chart, 'name: example-operator\n')
  assert.deepEqual(JSON.parse(entry('inventory')), ['example-operator', 'target-cluster-access'])

  catalog.defaultInitialVersion = '01.0.0'
  write(catalogPath, JSON.stringify(catalog))
  assert.match(failure('inventory'), /default/i)
  catalog.defaultInitialVersion = '1.0.0'
  catalog.components['example-operator'].initialVersion = '1.2.3-rc.1'
  write(catalogPath, JSON.stringify(catalog))
  assert.match(failure('inventory'), /example-operator/)
})
