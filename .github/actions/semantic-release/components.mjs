// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Plans and records releases per component so each can ship independently.
// Annotated tags preserve verified artifact digests and recoverable release notes.

import { execFileSync, spawnSync } from 'node:child_process'
import { appendFileSync, existsSync, mkdtempSync, rmSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { pathToFileURL } from 'node:url'

// New components can override this version in their catalog entry.
export const defaultInitialVersion = '0.1.0'

const sharedOperatorPaths = [
  'internal/common',
  'operators/shared/helm/operator-library',
  'flake.nix',
  'flake.lock',
  'nix/lib/operator-image.nix',
  'nix/lib/static-image.nix',
  'nix/lib/image-defaults.nix',
]

// Existing GHCR packages start one patch above their last numbered release.
// Only paths owned by the component qualify it for its first release.
// After its first tag, shared paths and locally imported APIs count too.
export const components = {
  'barbican-operator': {
    initialVersion: '0.8.1',
    paths: ['operators/barbican'],
    sharedPaths: sharedOperatorPaths,
  },
  'c5c3-operator': {
    initialVersion: '0.21.1',
    paths: ['operators/c5c3'],
    sharedPaths: sharedOperatorPaths,
  },
  'cinder-operator': {
    initialVersion: '0.7.1',
    paths: ['operators/cinder'],
    sharedPaths: sharedOperatorPaths,
  },
  'glance-operator': {
    initialVersion: '0.8.1',
    paths: ['operators/glance'],
    sharedPaths: sharedOperatorPaths,
  },
  'horizon-operator': {
    initialVersion: '0.9.1',
    paths: ['operators/horizon'],
    sharedPaths: sharedOperatorPaths,
  },
  'keystone-operator': {
    initialVersion: '0.16.1',
    paths: ['operators/keystone'],
    sharedPaths: sharedOperatorPaths,
  },
  'neutron-operator': {
    initialVersion: '0.8.1',
    paths: ['operators/neutron'],
    sharedPaths: sharedOperatorPaths,
  },
  'nova-operator': {
    initialVersion: '0.7.1',
    paths: ['operators/nova'],
    sharedPaths: sharedOperatorPaths,
  },
  'ovn-operator': {
    initialVersion: '0.7.1',
    paths: ['operators/ovn'],
    sharedPaths: sharedOperatorPaths,
  },
  'placement-operator': {
    initialVersion: '0.8.1',
    paths: ['operators/placement'],
    sharedPaths: sharedOperatorPaths,
  },
  'target-cluster-access': {
    initialVersion: '0.1.1',
    paths: ['deploy/bases/target-cluster-access'],
  },
}

export const target = 'target-cluster-access'
export const isStableVersion = version => typeof version === 'string' &&
  /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.test(version) &&
  version.split('.').every(part => Number.isSafeInteger(Number(part)))

// Git history filtering and git ls-tree must read the same literal paths.
function isPathList(paths) {
  return Array.isArray(paths) && paths.every(path => typeof path === 'string' &&
    !path.startsWith(':') && !/[*?\[\\]/u.test(path) &&
    path.split('/').every(part => part !== '' && part !== '.' && part !== '..'))
}

export function componentCatalog(cwd = '.') {
  if (!isStableVersion(defaultInitialVersion)) throw Error('Invalid defaultInitialVersion')
  if (!components || typeof components !== 'object' || Array.isArray(components) || !Object.hasOwn(components, target)) {
    throw Error('Expected a components object including ' + target)
  }
  if (Object.hasOwn(components, 'openbao-operator')) {
    throw Error('openbao-operator is an upstream distribution dependency')
  }
  const versions = new Map()
  for (const name of Object.keys(components).sort()) {
    const settings = components[name]
    if (name !== target && !/^[a-z0-9]+(?:-[a-z0-9]+)*-operator$/.test(name)) {
      throw Error('Invalid component name ' + name)
    }
    if (!settings || typeof settings !== 'object' || Array.isArray(settings) ||
        Object.keys(settings).some(key => !['initialVersion', 'paths', 'sharedPaths'].includes(key)) ||
        (Object.hasOwn(settings, 'initialVersion') && !isStableVersion(settings.initialVersion))) {
      throw Error('Invalid settings or initialVersion for ' + name)
    }
    if (!isPathList(settings.paths) || !settings.paths.length) throw Error('Invalid paths for ' + name)
    if (Object.hasOwn(settings, 'sharedPaths') && !isPathList(settings.sharedPaths)) {
      throw Error('Invalid sharedPaths for ' + name)
    }
    if (name !== target && !existsSync(join(cwd, `operators/${name.slice(0, -9)}/go.mod`))) {
      throw Error('Missing operator module for ' + name)
    }
    const metadata = readFileSync(join(cwd, chartPath(name), 'Chart.yaml'), 'utf8')
    if (!metadata.split('\n').includes('name: ' + name)) throw Error('Unexpected chart for ' + name)
    versions.set(name, settings.initialVersion ?? defaultInitialVersion)
  }
  return versions
}

function chartPath(name) {
  return name === target ? 'deploy/bases/' + target : `operators/${name.slice(0, -9)}/helm/${name}`
}

export function componentPaths(name, cwd = '.') {
  const { paths, sharedPaths = [] } = components[name]
  const inputs = [...paths, ...sharedPaths]
  if (name === target) return inputs
  const dir = 'operators/' + name.slice(0, -9)
  const module = readFileSync(join(cwd, dir, 'go.mod'), 'utf8')
  for (const [, sibling] of module.matchAll(/^replace github\.com\/c5c3\/cobaltcore\/operators\/([a-z0-9-]+) => \.\.\/\1$/gm)) {
    // A local replacement pulls the sibling's API and module dependencies
    // into this build. Its private controller changes stay with the sibling.
    inputs.push(`operators/${sibling}/api`, `operators/${sibling}/go.mod`, `operators/${sibling}/go.sum`)
  }
  return inputs
}

export const conventional = { parserOpts: {
  headerPattern: /^(\w*)(?:\((.*)\))?!?: (.*)$/,
  breakingHeaderPattern: /^(\w*)(?:\((.*)\))?!: (.*)$/,
  headerCorrespondence: ['type', 'scope', 'subject'],
}}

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
    const { planComponents } = await import('./distribution-components.mjs')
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
    const { publishedPins } = await import('./distribution-components.mjs')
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

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  cli(process.argv.slice(2)).catch(error => {
    console.error(error)
    process.exitCode = 1
  })
}
