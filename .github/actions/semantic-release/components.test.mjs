// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Uses local fixtures to verify each component can plan and tag releases
// independently and recover its release notes.

import assert from 'node:assert/strict'
import {spawnSync} from 'node:child_process'
import {chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync} from 'node:fs'
import {tmpdir} from 'node:os'
import {dirname, join} from 'node:path'
import {fileURLToPath} from 'node:url'
import test from 'node:test'
import {inventory} from './components.mjs'

const cli = fileURLToPath(new URL('./components.mjs', import.meta.url))

test('preview, record and recover independent releases for the complete repository inventory', t => {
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

  git('init', '-b', 'main')
  git('config', 'user.name', 'Release Fixture')
  git('config', 'user.email', 'fixture@example.invalid')
  git('init', '--bare', join(dir, 'origin'))
  git('remote', 'add', 'origin', join(dir, 'origin'))
  const names = inventory()
  assert.deepEqual(names, Object.keys(JSON.parse(readFileSync('releases/component-adoption.json'))).sort())
  for (const name of names) {
    if (name === 'target-cluster-access') {
      write('deploy/bases/' + name + '/Chart.yaml', 'name: ' + name + '\n')
    } else {
      const op = 'operators/' + name.slice(0, -9)
      write(op + '/helm/' + name + '/Chart.yaml', 'name: ' + name + '\n')
      copyFileSync(op + '/go.mod', join(cwd, op, 'go.mod'))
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
  const stale = spawnSync(process.execPath, [cli, 'record', 'keystone-operator', '0.5.2'], {cwd, env})
  assert.notEqual(stale.status, 0)
  assert.match(stale.stderr.toString(), /Component release plan changed/)
  assert.equal(git('tag', '--list', 'keystone-operator-v0.5.2'), '')

  const revision = git('rev-parse', 'HEAD')
  const digest = 'sha256:' + 'a'.repeat(64)
  write('keystone-operator.pins.json', JSON.stringify({version: '0.5.1',
    chart: {repository: 'ghcr.io/c5c3/charts/keystone-operator', revision, digest},
    image: {repository: 'ghcr.io/c5c3/keystone-operator', revision, digest}}))
  // A failed GitHub release upload leaves the annotated tag recoverable.
  writeFileSync(join(dir, 'gh'), '#!/bin/sh\nexit 1\n')
  chmodSync(join(dir, 'gh'), 0o755)
  const recorded = spawnSync(process.execPath, [cli, 'record', 'keystone-operator', '0.5.1'], {cwd, env})
  assert.notEqual(recorded.status, 0)
  assert.equal(git('rev-parse', 'keystone-operator-v0.5.1^{commit}'), git('rev-parse', 'HEAD'))
  assert.match(git('for-each-ref', '--format=%(contents)', 'refs/tags/keystone-operator-v0.5.1'), /repair controller/)
  assert.match(git('ls-remote', 'origin', 'refs/tags/keystone-operator-v0.5.1'), /keystone-operator-v0.5.1/)
  writeFileSync(join(dir, 'gh'), '#!/bin/sh\ncase "$2" in view) test -f "$GH_STATE";; create) touch "$GH_STATE";; *) exit 2;; esac\n')
  entry('restore-notes')
  assert.ok(existsSync(env.GH_STATE))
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
  assert.equal(shared.builds.length, 20)
  assert.equal(shared.planned.find(row => row.component === 'target-cluster-access').version, '0.5.1')
  assert.equal(shared.planned.find(row => row.component === 'keystone-operator').version, '0.6.0')
  assert.match(readFileSync(join(cwd, 'nova-operator.notes.md'), 'utf8'), /shared retry/)
  assert.doesNotMatch(readFileSync(join(cwd, 'nova-operator.notes.md'), 'utf8'), /change versioned API/)
})
