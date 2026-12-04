// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Tests version bumps and notes across distribution tags in a temporary Git repo.
// This guards the boundary between component and distribution history.

import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { pathToFileURL } from 'node:url'
import test from 'node:test'
import { catalogModule, catalogPath, installReleaseTools } from './catalog-fixture.mjs'

async function fixture(t) {
  const cwd = mkdtempSync(join(tmpdir(), 'distribution-history-'))
  t.after(() => rmSync(cwd, { recursive: true, force: true }))
  const env = { ...process.env, GIT_ALLOW_PROTOCOL: 'file', GIT_CONFIG_GLOBAL: '/dev/null', GIT_CONFIG_NOSYSTEM: '1' }
  const git = (...args) => execFileSync('git', args, { cwd, env, encoding: 'utf8' }).trim()
  git('init', '-q', '-b', 'main')
  git('config', 'user.name', 'Release fixture')
  git('config', 'user.email', 'fixture@example.invalid')
  git('config', 'commit.gpgsign', 'false')
  function write(path, contents) {
    const file = join(cwd, path)
    mkdirSync(dirname(file), { recursive: true })
    writeFileSync(file, contents)
  }
  function commit(path, message, content = message) {
    write(path, content)
    git('add', '.')
    git('commit', '-qm', message)
    return { hash: git('rev-parse', 'HEAD'), message }
  }
  installReleaseTools(cwd)
  write('.git/info/exclude', 'node_modules\n')
  const catalog = {defaultInitialVersion: '0.1.0', components: {
    'keystone-operator': {paths: ['operators/keystone'], sharedPaths: ['internal/common', 'shared/auth']},
    'target-cluster-access': {paths: ['deploy/bases/target-cluster-access']},
  }}
  write(catalogPath, catalogModule(catalog))
  write('package.json', JSON.stringify({ repository: 'https://github.com/example/release-fixture.git' }))
  write('operators/keystone/go.mod', 'module example/keystone')
  write('operators/keystone/helm/keystone-operator/Chart.yaml', 'name: keystone-operator')
  write('deploy/bases/target-cluster-access/Chart.yaml', 'name: target-cluster-access')
  commit('README', 'chore: initialize')
  const scripts = dirname(join(cwd, catalogPath))
  const { distributionHistory } = await import(pathToFileURL(join(scripts, 'distribution-history.mjs')))
  const { planComponents, publishedPins } = await import(pathToFileURL(join(scripts, 'distribution-components.mjs')))
  return {cwd, git, commit, catalog, scripts, distributionHistory, planComponents, publishedPins}
}

test('distribution version and notes follow shipped component, workload and installation changes', async t => {
  const {cwd, git, commit, catalog, distributionHistory} = await fixture(t)
  git('tag', 'v0.0.0')
  const first = commit('operators/keystone/federation.go', 'fix(keycloak): correct federation login')
  git('tag', 'v0.1.0-rc.1')
  const unrelated = commit('.github/workflows/ci.yaml', 'fix(ci): retry the build')
  const second = commit('releases/2026.1/source-refs.yaml', 'fix: select workload refs')
  const shared = commit('shared/auth/policy.yaml', 'fix: correct shared policy')
  const breaking = commit('deploy/bases/operators/releases/barbican-operator.yaml', 'fix(barbican)!: require a new installation value')
  catalog.defaultInitialVersion = '0.2.0'
  const defaults = commit(catalogPath, 'fix(ci): change the default starting version', catalogModule(catalog))
  const context = {
    cwd, env: {}, logger: { log() {} }, options: { repositoryUrl: 'https://github.com/fixture/release' },
    lastRelease: { gitTag: 'v0.1.0-rc.1', gitHead: first.hash },
    nextRelease: { gitTag: 'v0.1.0-rc.2', version: '0.1.0-rc.2', gitHead: second.hash },
    commits: [second, unrelated],
  }
  assert.equal(await distributionHistory.analyzeCommits({}, context), 'patch')
  assert.equal(await distributionHistory.analyzeCommits({}, { ...context, commits: [first] }), 'patch')
  assert.equal(await distributionHistory.analyzeCommits({}, { ...context, commits: [shared] }), 'patch')
  assert.equal(await distributionHistory.analyzeCommits({ bootstrap: true }, context), 'minor')
  assert.equal(await distributionHistory.analyzeCommits({}, { ...context, commits: [unrelated, defaults] }), null)
  assert.equal(await distributionHistory.analyzeCommits({}, { ...context, commits: [breaking] }), 'major')
  const notes = await distributionHistory.generateNotes({}, context)
  assert.match(notes, /correct federation login/)
  assert.match(notes, /select workload refs/)
  assert.match(notes, /Since v0.1.0-rc.1/)
  assert.doesNotMatch(notes, /retry the build/)
  delete catalog.components['keystone-operator']
  const retired = commit(catalogPath, 'feat: retire Keystone from this series', catalogModule(catalog))
  assert.equal(await distributionHistory.analyzeCommits({}, { ...context, commits: [retired] }), 'minor')
})

test('moving the JSON roster to commented JavaScript preserves distribution history', async t => {
  const {cwd, git, commit, catalog, distributionHistory} = await fixture(t)
  const oldFile = '.github/actions/semantic-release/components.json'
  commit(oldFile, 'chore: record the original roster', JSON.stringify(catalog))
  git('rm', oldFile)
  const source = catalogModule(catalog)
  const moved = commit(catalogPath, 'feat(ci): move and document the roster', '// First versions\n' + source)
  const context = {cwd, logger: {log() {}}, commits: [moved]}
  assert.equal(await distributionHistory.analyzeCommits({}, context), null)
  const edited = commit(catalogPath, 'fix(ci): clarify a comment', source + '\n// Component notes\n')
  assert.equal(await distributionHistory.analyzeCommits({}, {...context, commits: [edited]}), null)
})

test('stable on the series branch selects the tested RC commit after a backport', async t => {
  const {cwd, git, commit, scripts} = await fixture(t)
  git('switch', '-qc', 'release/0.1')
  const tested = commit('operators/keystone/login.go', 'fix(keycloak): correct login').hash
  const tag = 'v0.1.1-rc.2'
  git('tag', '-a', tag, '-m', 'tested candidate')
  const plan = (head, candidateTag = '', branch = 'release/0.1') => {
    execFileSync(process.execPath, [join(scripts, 'preview.mjs')], {
      cwd, stdio: 'pipe', env: { ...process.env, RELEASE_MODE: 'stable', CANDIDATE_TAG: candidateTag,
        GITHUB_REF_NAME: branch, GITHUB_SHA: head, GITHUB_OUTPUT: join(cwd, '.git/output'),
        GITHUB_STEP_SUMMARY: join(cwd, '.git/summary') },
    })
    return JSON.parse(readFileSync(join(cwd, 'release-plan.json')))
  }
  const expected = { candidateTag: tag, nextRelease: {name: 'v0.1.1', gitHead: tested, gitTag: 'v0.1.1', version: '0.1.1'} }
  assert.deepEqual(plan(tested), expected)
  rmSync(join(cwd, 'release-plan.json'))
  const tip = commit('operators/keystone/backport.go', 'fix: backport another fix').hash
  assert.deepEqual(plan(tip, tag), expected)
  assert.match(readFileSync(join(cwd, '.git/output'), 'utf8'), new RegExp('source=' + tested))
  assert.throws(() => plan(tip), /Specify the tested candidate_tag/)
  assert.throws(() => plan(tip, 'v0.2.0-rc.1'), /Expected an RC tag for release\/0.1/)
  assert.throws(() => plan(tip, tag, 'feature/0.1'), /Select a release\/X.Y branch/)
  git('switch', '-q', 'main')
  const outside = commit('main-only', 'chore: main only').hash
  git('tag', 'v0.1.1-rc.3', outside)
  assert.throws(() => plan(tip, 'v0.1.1-rc.3'), /outside the history of release\/0.1/)
})

test('a series picks the signed component release corresponding to a backport', async t => {
  const {cwd, git, commit, scripts, planComponents, publishedPins} = await fixture(t)
  function publish(name, version, revision, digit) {
    const kinds = name === 'target-cluster-access' ? ['chart'] : ['chart', 'image']
    const footer = kinds.map(kind => '- ' + kind + ' `ghcr.io/c5c3/' + (kind === 'chart' ? 'charts/' : '') +
      name + '@sha256:' + digit.repeat(64) + '`').join('\n')
    git('tag', '-a', '--cleanup=verbatim', name + '-v' + version, revision, '-m', 'Notes\n\n## Published artifacts\n\n' + footer)
  }
  const base = git('rev-parse', 'HEAD')
  git('tag', 'v0.1.0', base)
  publish('keystone-operator', '0.16.0', base, '1')
  publish('target-cluster-access', '0.1.0', base, '2')
  const fix = commit('operators/keystone/federation.go', 'fix(keycloak): correct federation login')
  const built = commit('docs/user.md', 'docs: explain the fix')
  const newer = commit('operators/keystone/new.go', 'feat(keystone): add another feature')
  publish('keystone-operator', '0.17.0', newer.hash, '3')

  git('switch', '-qc', 'release/0.1', base)
  commit('series.txt', 'chore: open the series')
  const baseline = await planComponents(cwd, 'HEAD')
  assert.equal(baseline['keystone-operator'].version, '0.16.0')
  git('cherry-pick', '-x', fix.hash)
  const pending = await planComponents(cwd, 'HEAD')
  assert.equal(pending['keystone-operator'].version, '0.16.1')
  assert.match(pending['keystone-operator'].notes, /correct federation login/)
  publish('keystone-operator', '0.16.1', built.hash, '4')
  const picked = await planComponents(cwd, 'HEAD')
  assert.equal(picked['keystone-operator'].version, '0.16.1')
  assert.equal(picked['keystone-operator'].source, built.hash)
  assert.equal(publishedPins(cwd, picked)['keystone-operator'].image.digest, 'sha256:' + '4'.repeat(64))
  assert.deepEqual(picked['target-cluster-access'], baseline['target-cluster-access'])

  // Run the workflow entry point against a local remote, with network protocols disabled.
  const remote = mkdtempSync(join(tmpdir(), 'distribution-remote-'))
  t.after(() => rmSync(remote, { recursive: true, force: true }))
  git('init', '--bare', '-q', '-b', 'main', remote)
  git('config', 'url.' + pathToFileURL(remote).href + '.insteadOf', 'https://github.com/example/release-fixture.git')
  git('remote', 'add', 'origin', 'https://github.com/example/release-fixture.git')
  git('push', '-q', '--tags', 'origin', 'main', 'release/0.1')
  execFileSync(process.execPath, [join(scripts, 'preview.mjs')], {
    cwd, env: { PATH: process.env.PATH, HOME: remote, GIT_ALLOW_PROTOCOL: 'file', GIT_CONFIG_GLOBAL: '/dev/null',
      GIT_CONFIG_NOSYSTEM: '1', GITHUB_REF_NAME: 'release/0.1', GITHUB_SHA: git('rev-parse', 'HEAD'),
      GITHUB_OUTPUT: join(remote, 'output'), GITHUB_STEP_SUMMARY: join(remote, 'summary'),
      RELEASE_MODE: 'candidate', RELEASE_PREVIEW: 'true' },
    stdio: 'pipe',
  })
  const plan = JSON.parse(readFileSync(join(cwd, 'release-plan.json')))
  assert.equal(plan.nextRelease.gitTag, 'v0.1.1-rc.1')
  assert.match(plan.nextRelease.notes, /correct federation login/)
  assert.deepEqual(plan.componentReleases, picked)
  rmSync(join(cwd, 'release-plan.json'))

  commit('operators/keystone/README.md', 'docs: clarify the series configuration')
  assert.deepEqual(await planComponents(cwd, 'HEAD'), picked)
  commit('internal/common/shared.go', 'fix: correct a shared build input')
  assert.equal((await planComponents(cwd, 'HEAD'))['keystone-operator'].version, '0.16.2')

  git('switch', '-q', 'main')
  assert.equal((await planComponents(cwd, 'HEAD'))['keystone-operator'].version, '0.17.0')
})
