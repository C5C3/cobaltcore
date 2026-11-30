// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Tests version bumps and notes across distribution tags in a temporary Git repo.
// This guards the boundary between component and distribution history.

import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import test from 'node:test'
import { distributionHistory } from './distribution-history.mjs'

test('distribution version and notes follow lock, workload and installation changes', async t => {
  const cwd = mkdtempSync(join(tmpdir(), 'distribution-history-'))
  t.after(() => rmSync(cwd, { recursive: true, force: true }))
  const git = (...args) => execFileSync('git', args, { cwd, encoding: 'utf8' }).trim()
  git('init', '-q')
  git('config', 'user.name', 'Release fixture')
  git('config', 'user.email', 'fixture@example.invalid')
  git('config', 'commit.gpgsign', 'false')
  function commit(path, message) {
    const file = join(cwd, path)
    mkdirSync(dirname(file), { recursive: true })
    writeFileSync(file, message)
    git('add', path)
    git('commit', '-qm', message)
    return { hash: git('rev-parse', 'HEAD'), message }
  }
  commit('README', 'chore: initialize')
  git('tag', 'v0.0.0')
  const first = commit('distribution/components.lock.json', 'fix: select first component')
  git('tag', 'v0.1.0-rc.1')
  const unrelated = commit('operators/nova/main.go', 'feat: extend Nova alone')
  const adoption = commit('releases/component-adoption.json', 'feat: adopt component alone')
  const second = commit('releases/2026.1/source-refs.yaml', 'fix: select workload refs')
  const breaking = commit('deploy/bases/operators/releases/barbican-operator.yaml', 'fix(distribution)!: require a new installation value')
  const context = {
    cwd, env: {}, logger: { log() {} }, options: { repositoryUrl: 'https://github.com/fixture/release' },
    lastRelease: { gitTag: 'v0.1.0-rc.1', gitHead: first.hash },
    nextRelease: { gitTag: 'v0.1.0-rc.2', version: '0.1.0-rc.2', gitHead: second.hash },
    commits: [second, adoption, unrelated],
  }
  assert.equal(await distributionHistory.analyzeCommits({}, context), 'patch')
  assert.equal(await distributionHistory.analyzeCommits({ bootstrap: true }, context), 'minor')
  assert.equal(await distributionHistory.analyzeCommits({}, { ...context, commits: [adoption, unrelated] }), null)
  assert.equal(await distributionHistory.analyzeCommits({}, { ...context, commits: [breaking] }), 'major')
  const notes = await distributionHistory.generateNotes({}, context)
  assert.match(notes, /select first component/)
  assert.match(notes, /select workload refs/)
  assert.match(notes, /Since v0.1.0-rc.1/)
  assert.doesNotMatch(notes, /extend Nova alone|adopt component alone/)
})
