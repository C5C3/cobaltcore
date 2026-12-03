// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

import { execFileSync } from 'node:child_process'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import semver from 'semver'
import { generateNotes } from '@semantic-release/release-notes-generator'
import { analyzeCommits } from '@semantic-release/commit-analyzer'
import { componentCatalog, componentPaths, conventional, isStableVersion, target } from './component-catalog.mjs'

function componentHistory(git, from, to, paths) {
  const range = from ? from + '..' + to : to
  const fields = git('log', '--topo-order', '--full-history', '-z', '--format=%H%x00%B', range, '--', ...paths).split('\0')
  const commits = []
  for (let i = 0; i + 1 < fields.length; i += 2) commits.push({ hash: fields[i], message: fields[i + 1].trim() })
  return commits
}

// A release branch may have published a component at a commit that was cherry-picked
// or never merged into this branch. Find the equivalent component tree here so
// changes already shipped in another series are counted only once.
async function planComponent(git, cwd, head, name, initial, adopted) {
  const prefix = name + '-v'
  const tags = (...args) => git('tag', ...args, '--sort=-version:refname', '--list', prefix + '*')
    .split('\n').filter(tag => isStableVersion(tag.slice(prefix.length)))
  const published = tags()
  const merged = tags('--merged', head)[0]
  let previous = merged && { version: merged.slice(prefix.length), source: git('rev-parse', merged + '^{commit}') }
  if (!previous && adopted && git('merge-base', adopted.chart.revision, head) === adopted.chart.revision) {
    previous = { version: adopted.version, source: adopted.chart.revision }
  }
  let since = previous?.source
  const paths = componentPaths(name, cwd)
  const newer = published.filter(tag => !previous || semver.gt(tag.slice(prefix.length), previous.version))
  if (newer.length) {
    const tree = rev => git('ls-tree', '--full-tree', rev, '--', ...paths)
    const versions = new Map()
    for (const tag of newer) {
      const snapshot = tree(tag)
      if (!versions.has(snapshot)) versions.set(snapshot, tag)
    }
    const history = git('rev-list', '--topo-order', '--full-history', since ? since + '..' + head : head, '--', ...paths)
    for (const revision of new Set([head, ...history.split('\n').filter(Boolean)])) {
      const tag = versions.get(tree(revision))
      if (!tag) continue
      previous = { version: tag.slice(prefix.length), source: git('rev-parse', tag + '^{commit}') }
      since = revision
      break
    }
  }
  // Before registration, only a component's own commits qualify for its initial release.
  const commits = componentHistory(git, since, head, previous ? paths : paths.slice(0, 1))
  const context = { cwd, commits, logger: { log() {} }, options: { repositoryUrl: 'https://github.com/C5C3/cobaltcore' } }
  const bump = await analyzeCommits(conventional, context)
  if (!bump) return previous
  let version = previous ? semver.inc(previous.version, bump) : initial
  // Other maintenance series can occupy a number without sharing its source.
  while (published.includes(prefix + version)) version = semver.inc(version, bump)
  const notes = await generateNotes(conventional, { ...context,
    lastRelease: previous ? { gitTag: prefix + previous.version, gitHead: previous.source } : {},
    nextRelease: { version, gitTag: prefix + version, gitHead: head },
  })
  return { version, source: head, notes }
}

function componentPin(git, name, tag, adopted) {
  const version = tag.slice(name.length + 2)
  const revision = git('rev-parse', tag + '^{commit}')
  if (adopted?.version === version) {
    if (revision !== adopted.chart.revision) throw Error('Adopted tag moved: ' + tag)
    return adopted
  }
  const notes = git('for-each-ref', '--format=%(contents)', 'refs/tags/' + tag)
  const footer = notes.split('\n## Published artifacts\n')
  if (footer.length < 2) throw Error('Missing published artifact references on ' + tag)
  const lines = footer.at(-1).split('\n')
  const pin = { version }
  for (const kind of name === target ? ['chart'] : ['chart', 'image']) {
    const repository = 'ghcr.io/c5c3/' + (kind === 'chart' ? 'charts/' : '') + name
    const prefix = '- ' + kind + ' `' + repository + '@'
    const refs = lines.filter(row => row.startsWith(prefix))
    const digest = refs[0]?.slice(prefix.length, -1)
    if (refs.length !== 1 || !refs[0].endsWith('`') || !/^sha256:[0-9a-f]{64}$/.test(digest)) {
      throw Error('Missing verified ' + kind + ' digest on ' + tag)
    }
    pin[kind] = { repository, revision, digest }
  }
  return pin
}

function gitIn(cwd) {
  return (...args) => execFileSync('git', args, { cwd, encoding: 'utf8', maxBuffer: 64 * 1024 * 1024 }).trimEnd()
}

export async function planComponents(cwd, revision, { requireAll = false } = {}) {
  const git = gitIn(cwd)
  const head = git('rev-parse', revision + '^{commit}')
  const adoption = JSON.parse(readFileSync(join(cwd, 'releases/component-adoption.json'), 'utf8'))
  const releases = {}
  for (const [name, initial] of componentCatalog(cwd)) {
    const release = await planComponent(git, cwd, head, name, initial, adoption[name])
    if (release) releases[name] = release
    else if (requireAll) throw Error('No release-worthy history or published version for ' + name)
  }
  return releases
}

export function publishedPins(cwd, releases) {
  const git = gitIn(cwd)
  const adopted = JSON.parse(readFileSync(join(cwd, 'releases/component-adoption.json'), 'utf8'))
  const pins = {}
  for (const name of componentCatalog(cwd).keys()) {
    const { version, source } = releases[name]
    if (!isStableVersion(version)) throw Error('Invalid planned version for ' + name)
    const pin = componentPin(git, name, name + '-v' + version, adopted[name])
    if (pin.chart.revision !== source) throw Error('Published source differs from the plan for ' + name)
    pins[name] = pin
  }
  return pins
}
