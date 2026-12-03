// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Plans and records releases per component so each can ship independently.
// Annotated tags preserve verified artifact digests and recoverable release notes.

import { execFileSync, spawnSync } from 'node:child_process'
import { appendFileSync, mkdtempSync, rmSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { pathToFileURL } from 'node:url'
import { componentCatalog, isStableVersion, target } from './component-catalog.mjs'
import { planComponents, publishedPins } from './distribution-components.mjs'

const git = (...args) => execFileSync('git', args, {encoding: 'utf8'}).trim()
const hasTag = tag => Boolean(git('tag', '--list', tag))

function candidatePlan() {
  const plan = JSON.parse(readFileSync('release-plan.json'))
  const head = git('rev-parse', 'HEAD')
  if (plan.nextRelease.gitHead !== head || (process.env.GITHUB_SHA && head !== process.env.GITHUB_SHA)) {
    throw Error('The candidate plan belongs to a different checkout')
  }
  return plan
}

async function cli([command, name, expected]) {
  const catalog = componentCatalog()
  if (command === 'inventory') return console.log(JSON.stringify([...catalog.keys()]))
  if (command === 'pending') {
    const releases = await planComponents(process.cwd(), 'HEAD')
    const pending = Object.entries(releases).filter(([, release]) => Object.hasOwn(release, 'notes'))
    const summary = pending.map(([component, release]) => '- ' + component + ' ' + release.version).join('\n')
    const report = '### Pending component versions\n\n' + (summary || 'No pending component releases.') + '\n'
    console.log(report)
    if (process.env.GITHUB_STEP_SUMMARY) appendFileSync(process.env.GITHUB_STEP_SUMMARY, report)
    return
  }
  const plan = candidatePlan()
  if (command === 'pins') {
    plan.components = publishedPins(process.cwd(), plan.componentReleases)
    writeFileSync('release-plan.json', JSON.stringify(plan) + '\n')
    return
  }
  if (command === 'plan') {
    const planned = [], builds = []
    for (const component of catalog.keys()) {
      const release = plan.componentReleases[component]
      if (!release || !isStableVersion(release.version)) throw Error('Missing candidate selection for ' + component)
      const { version, source } = release
      const tag = component + '-v' + version
      if (hasTag(tag)) {
        if (git('rev-parse', tag + '^{commit}') !== source) throw Error('Component tag conflict: ' + tag)
        if (git('cat-file', '-t', tag) === 'tag') ensureNotes(tag)
        continue
      }
      if (!Object.hasOwn(release, 'notes') || source !== plan.nextRelease.gitHead) throw Error('Missing frozen tag: ' + tag)
      planned.push({component, version, source})
      if (component !== target) {
        for (const [arch, runner] of [['amd64','ubuntu-latest'], ['arm64','ubuntu-24.04-arm']]) {
          builds.push({component, arch, runner})
        }
      }
    }
    for (const [key, entries] of Object.entries({planned, builds})) {
      appendFileSync(process.env.GITHUB_OUTPUT, key + '=' + JSON.stringify(entries) + '\n')
    }
    return
  }
  const release = plan.componentReleases[name]
  if (command !== 'record' || !catalog.has(name) || !isStableVersion(expected) ||
      release?.version !== expected || release.source !== plan.nextRelease.gitHead || !Object.hasOwn(release, 'notes')) {
    throw Error('Component release plan changed for ' + name)
  }
  const tag = name + '-v' + expected
  if (!hasTag(tag)) {
    const pin = JSON.parse(readFileSync(name + '.pins.json', 'utf8'))
    const kinds = name === target ? ['chart'] : ['chart', 'image']
    const refs = kinds.map(kind => {
      const artifact = pin[kind]
      const repository = 'ghcr.io/c5c3/' + (kind === 'chart' ? 'charts/' : '') + name
      if (pin.version !== expected || artifact.revision !== release.source || artifact.repository !== repository ||
          !/^sha256:[a-f0-9]{64}$/.test(artifact.digest)) throw Error('Invalid verified pin for ' + tag)
      return '- ' + kind + ' `' + repository + '@' + artifact.digest + '`'
    })
    const notes = release.notes + '\n\n## Published artifacts\n\n' + refs.join('\n') + '\n'
    execFileSync('git', ['tag', '-a', '--cleanup=verbatim', '-F', '-', tag, release.source], {input: notes})
  }
  if (git('rev-parse', tag + '^{commit}') !== release.source) throw Error('Component tag conflict: ' + tag)
  git('-c', 'credential.https://github.com.helper=!gh auth git-credential', 'push', 'origin', 'refs/tags/' + tag)
  ensureNotes(tag)
}

function ensureNotes(tag) {
  if (spawnSync('gh', ['release', 'view', tag], {stdio: 'ignore'}).status === 0) return
  const notes = git('for-each-ref', '--format=%(contents)', 'refs/tags/' + tag)
  if (!notes) throw Error('Missing annotated release notes for ' + tag)
  const dir = mkdtempSync(join(tmpdir(), 'component-notes-'))
  try {
    const path = join(dir, 'RELEASE_NOTES.md')
    writeFileSync(path, notes + '\n')
    const args = notes.length <= 120000 ? ['--notes-file', path] :
      [path, '--notes', 'The full component changelog is attached as RELEASE_NOTES.md.']
    execFileSync('gh', ['release', 'create', tag, '--verify-tag', '--latest=false', '--title', tag, ...args])
  } finally {
    rmSync(dir, {recursive: true, force: true})
  }
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) await cli(process.argv.slice(2))
