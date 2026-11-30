// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Plans and records releases per component so each can ship independently.
// Annotated tags preserve verified artifact digests and recoverable release notes.

import { execFileSync, spawnSync } from 'node:child_process'
import { appendFileSync, existsSync, mkdtempSync, rmSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { pathToFileURL } from 'node:url'
import { analyzeCommits } from '@semantic-release/commit-analyzer'
import { generateNotes } from '@semantic-release/release-notes-generator'
import semanticRelease from 'semantic-release'

const git = (...args) => execFileSync('git', args, {encoding: 'utf8'}).trim()
const target = 'target-cluster-access'
const catalogFile = '.github/actions/semantic-release/components.json'
const isStableVersion = version => typeof version === 'string' &&
  /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.test(version) &&
  version.split('.').every(part => Number.isSafeInteger(Number(part)))

function componentCatalog() {
  const catalog = JSON.parse(readFileSync(catalogFile, 'utf8'))
  if (!catalog || !isStableVersion(catalog.defaultInitialVersion) ||
      (Object.hasOwn(catalog, '$comment') && typeof catalog.$comment !== 'string') ||
      Object.keys(catalog).some(key => !['$comment', 'defaultInitialVersion', 'components'].includes(key))) {
    throw Error('Invalid defaultInitialVersion, $comment or unexpected field in ' + catalogFile)
  }
  const {components} = catalog
  if (!components || typeof components !== 'object' || Array.isArray(components) || !Object.hasOwn(components, target)) {
    throw Error('Expected a components object including ' + target + ' in ' + catalogFile)
  }
  if (Object.hasOwn(components, 'openbao-operator')) {
    throw Error('openbao-operator is an upstream distribution dependency')
  }
  const versions = new Map()
  for (const name of Object.keys(components).sort()) {
    const settings = components[name]
    if (name !== target && !/^[a-z0-9]+(?:-[a-z0-9]+)*-operator$/.test(name)) {
      throw Error('Invalid component name ' + name + ' in ' + catalogFile)
    }
    if (!settings || typeof settings !== 'object' || Array.isArray(settings) ||
        Object.keys(settings).some(key => key !== 'initialVersion') ||
        (Object.hasOwn(settings, 'initialVersion') && !isStableVersion(settings.initialVersion))) {
      throw Error('Invalid settings or initialVersion for ' + name + ' in ' + catalogFile)
    }
    if (name !== target && !existsSync(`operators/${name.slice(0, -9)}/go.mod`)) {
      throw Error('Missing operator module for ' + name)
    }
    const metadata = readFileSync(chartPath(name) + '/Chart.yaml', 'utf8')
    if (!metadata.split('\n').includes('name: ' + name)) throw Error('Unexpected chart for ' + name)
    versions.set(name, settings.initialVersion ?? catalog.defaultInitialVersion)
  }
  return versions
}

export function inventory() {
  return [...componentCatalog().keys()]
}

function chartPath(name) {
  return name === target ? 'deploy/bases/' + target : `operators/${name.slice(0, -9)}/helm/${name}`
}

export function componentPaths(name) {
  // target-cluster-access ships a chart only. Operators also depend on Go,
  // the shared Helm library and the Nix files that build their images.
  if (name === target) return [chartPath(name)]
  const dir = 'operators/' + name.slice(0, -9)
  const module = readFileSync(dir + '/go.mod', 'utf8')
  const paths = [dir, 'internal/common', 'operators/shared/helm/operator-library', 'flake.nix',
    'flake.lock', 'nix/lib/operator-image.nix', 'nix/lib/static-image.nix', 'nix/lib/image-defaults.nix']
  for (const [, sibling] of module.matchAll(/^replace github\.com\/c5c3\/cobaltcore\/operators\/([a-z0-9-]+) => \.\.\/\1$/gm)) {
    // A local replacement pulls the sibling's API and module dependencies
    // into this build. Its private controller changes stay with the sibling.
    paths.push(`operators/${sibling}/api`, `operators/${sibling}/go.mod`, `operators/${sibling}/go.sum`)
  }
  return paths
}

const conventional = { parserOpts: {
  headerPattern: /^(\w*)(?:\((.*)\))?!?: (.*)$/,
  breakingHeaderPattern: /^(\w*)(?:\((.*)\))?!: (.*)$/,
  headerCorrespondence: ['type', 'scope', 'subject'],
}}

function releaseDetails(name, startingVersion, {lastRelease, nextRelease}) {
  // An adopted tag counts as release history. Once a tag exists, the
  // commit analyzer owns the bump. Only the first release uses the catalog.
  if (lastRelease.version) return nextRelease
  const gitTag = name + '-v' + startingVersion
  return {...nextRelease, version: startingVersion, gitTag, name: gitTag}
}

export function componentPlugin(name, startingVersion) {
  const paths = componentPaths(name)
  let included
  function filter(context) {
    if (!included) {
      const until = git('rev-parse', 'HEAD')
      const since = context.lastRelease.gitHead
      const range = since ? since + '..' + until : until
      // Before the first tag, use the component's own history. Older changes
      // to shared inputs would otherwise appear in every new component.
      const releasePaths = since ? paths : paths.slice(0, 1)
      included = new Set(git('log', '--full-history', '--format=%H', range, '--', ...releasePaths).split('\n'))
    }
    // Keep only commits that touched these paths. Using the same list in
    // both hooks keeps the version bump and the release notes in sync.
    return {...context, commits: context.commits.filter(commit => included.has(commit.hash))}
  }
  return {
    analyzeCommits: (_, context) => analyzeCommits(conventional, filter(context)),
    generateNotes: (_, context) => generateNotes(conventional, {...filter(context),
      nextRelease: releaseDetails(name, startingVersion, context),
      options: {...context.options, repositoryUrl: 'https://github.com/C5C3/cobaltcore'}}),
  }
}

async function release(name, repositoryUrl, startingVersion, expected) {
  process.env.RELEASE_COMPONENT = name
  // Use semantic-release to analyze commits and generate notes. Record the
  // actual version after verifying the published artifacts.
  const result = await semanticRelease({
    repositoryUrl, branches: ['main'], tagFormat: name + '-v${version}',
    plugins: [componentPlugin(name, startingVersion)], dryRun: true, ci: false,
  })
  if (!result?.nextRelease) {
    // During planning this means there is no work. During recording it can
    // also mean a previous attempt tagged HEAD before uploading its notes.
    if (expected && !git('tag', '--points-at', 'HEAD', '--list', name + '-v' + expected)) {
      throw Error('Missing component tag after publication for ' + name)
    }
    return
  }
  const nextRelease = releaseDetails(name, startingVersion, result)
  if (nextRelease.version !== result.nextRelease.version) {
    console.log(`First release of ${name}: catalog selects ${nextRelease.version} (semantic-release dry-run default: ${result.nextRelease.version})`)
  }
  if (nextRelease.gitHead !== git('rev-parse', 'HEAD') ||
      (process.env.GITHUB_SHA && nextRelease.gitHead !== process.env.GITHUB_SHA) ||
      (expected && nextRelease.version !== expected)) throw Error('Component release plan changed for ' + name)
  return nextRelease
}

async function cli([command, name, expected]) {
  const catalog = componentCatalog()
  if (command === 'inventory') return console.log(JSON.stringify([...catalog.keys()]))
  if (command === 'restore-notes') {
    // New releases store their notes in annotated tags. Adoption creates
    // lightweight tags solely to mark the original published commits.
    for (const component of catalog.keys()) {
      const tag = git('tag', '--merged', 'HEAD', '--sort=-version:refname', '--list', component + '-v*').split('\n')[0]
      if (tag && git('cat-file', '-t', tag) === 'tag') ensureNotes(tag)
    }
    return
  }
  if (!['plan', 'record'].includes(command)) throw Error('Expected inventory, plan or record NAME VERSION')
  // A protected main can advance while the native builders are running.
  // Give semantic-release the exact branch it previewed, then push only the
  // verified component tag to origin. Never push a branch from a release job.
  const snapshot = mkdtempSync(join(tmpdir(), 'component-history-'))
  try {
    git('clone', '--bare', '--shared', '.', snapshot)
    git('--git-dir', snapshot, 'update-ref', 'refs/heads/main', git('rev-parse', 'HEAD'))
    await run(command, name, expected, catalog, pathToFileURL(snapshot).href)
  } finally {
    rmSync(snapshot, {recursive: true, force: true})
  }
}

async function run(command, name, expected, catalog, repositoryUrl) {
  if (command === 'record' && catalog.has(name) && isStableVersion(expected)) {
    const tag = name + '-v' + expected
    const result = await release(name, repositoryUrl, catalog.get(name), expected)
    if (result) {
      // The publisher wrote this pin after signing. Bind each digest to the
      // planned version and commit before making the tag a release baseline.
      const pin = JSON.parse(readFileSync(name + '.pins.json', 'utf8'))
      const kinds = name === target ? ['chart'] : ['chart', 'image']
      const refs = kinds.map(kind => {
        const artifact = pin[kind]
        const repository = 'ghcr.io/c5c3/' + (kind === 'chart' ? 'charts/' : '') + name
        if (pin.version !== expected || artifact.revision !== result.gitHead || artifact.repository !== repository ||
            !/^sha256:[a-f0-9]{64}$/.test(artifact.digest)) throw Error('Invalid verified pin for ' + tag)
        return '- ' + kind + ' `' + repository + '@' + artifact.digest + '`'
      })
      const notes = result.notes + '\n\n## Published artifacts\n\n' + refs.join('\n') + '\n'
      execFileSync('git', ['tag', '-a', '--cleanup=verbatim', '-F', '-', tag, result.gitHead], {input: notes})
    }
    git('-c', 'credential.https://github.com.helper=!gh auth git-credential', 'push', 'origin', 'refs/tags/' + tag)
    ensureNotes(tag)
    return
  }
  if (command !== 'plan') throw Error('Expected inventory, plan or record NAME VERSION')
  const planned = [], builds = []
  for (const [component, startingVersion] of catalog) {
    const result = await release(component, repositoryUrl, startingVersion)
    if (!result) continue
    const {version, gitHead, notes} = result
    console.log('Planned ' + result.gitTag)
    planned.push({component, version, source: gitHead})
    writeFileSync(component + '.notes.md', notes)
    if (component !== target) {
      for (const [arch, runner] of [['amd64','ubuntu-latest'], ['arm64','ubuntu-24.04-arm']]) {
        builds.push({component, arch, runner})
      }
    }
  }
  const outputs = {planned, builds}
  for (const [key, entries] of Object.entries(outputs)) {
    appendFileSync(process.env.GITHUB_OUTPUT, key + '=' + JSON.stringify(entries) + '\n')
  }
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
