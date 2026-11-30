// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Plans and records releases per component so each can ship independently.
// Annotated tags preserve verified artifact digests and recoverable release notes.

import { execFileSync, spawnSync } from 'node:child_process'
import { appendFileSync, existsSync, mkdtempSync, rmSync, readFileSync, readdirSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { pathToFileURL } from 'node:url'
import { analyzeCommits } from '@semantic-release/commit-analyzer'
import { generateNotes } from '@semantic-release/release-notes-generator'
import semanticRelease from 'semantic-release'

const git = (...args) => execFileSync('git', args, {encoding: 'utf8'}).trim()
const target = 'target-cluster-access'

export function inventory() {
  const names = readdirSync('operators').filter(op => existsSync(`operators/${op}/go.mod`))
    .map(op => op + '-operator')
  names.push(target)
  for (const name of names) {
    const metadata = readFileSync(chartPath(name) + '/Chart.yaml', 'utf8')
    if (!metadata.split('\n').includes('name: ' + name)) throw Error('Unexpected chart for ' + name)
  }
  return names.sort()
}

function chartPath(name) {
  return name === target ? 'deploy/bases/' + target : `operators/${name.slice(0, -9)}/helm/${name}`
}

export function componentPaths(name) {
  if (name === target) return [chartPath(name)]
  const dir = 'operators/' + name.slice(0, -9)
  const module = readFileSync(dir + '/go.mod', 'utf8')
  const paths = [dir, 'internal/common', 'operators/shared/helm/operator-library', 'flake.nix',
    'flake.lock', 'nix/lib/operator-image.nix', 'nix/lib/static-image.nix', 'nix/lib/image-defaults.nix']
  for (const [, sibling] of module.matchAll(/^replace github\.com\/c5c3\/cobaltcore\/operators\/(\w+) => \.\.\/\1$/gm)) {
    paths.push(`operators/${sibling}/api`, `operators/${sibling}/go.mod`, `operators/${sibling}/go.sum`)
  }
  return paths
}

const conventional = { parserOpts: {
  headerPattern: /^(\w*)(?:\((.*)\))?!?: (.*)$/,
  breakingHeaderPattern: /^(\w*)(?:\((.*)\))?!: (.*)$/,
  headerCorrespondence: ['type', 'scope', 'subject'],
}}

export function componentPlugin(name, expected) {
  const paths = componentPaths(name)
  let included
  function filter(context) {
    if (!included) {
      const until = git('rev-parse', 'HEAD')
      const since = context.lastRelease.gitHead
      const range = since ? since + '..' + until : until
      included = new Set(git('log', '--full-history', '--format=%H', range, '--', ...paths).split('\n'))
    }
    return {...context, commits: context.commits.filter(commit => included.has(commit.hash))}
  }
  return {
    analyzeCommits: (_, context) => analyzeCommits(conventional, filter(context)),
    generateNotes: (_, context) => generateNotes(conventional, {...filter(context),
      options: {...context.options, repositoryUrl: 'https://github.com/C5C3/cobaltcore'}}),
    verifyRelease(_, {nextRelease}) {
      if (nextRelease.gitHead !== git('rev-parse', 'HEAD') ||
          (process.env.GITHUB_SHA && nextRelease.gitHead !== process.env.GITHUB_SHA) ||
          (expected && nextRelease.version !== expected)) throw Error('Component release plan changed for ' + name)
    },
  }
}

async function release(name, repositoryUrl, expected) {
  process.env.RELEASE_COMPONENT = name
  const tags = git('tag', '--merged', 'HEAD', '--list', name + '-v*')
  if (!tags) throw Error('Verify and adopt the existing published version of ' + name + ' first')
  const result = await semanticRelease({
    repositoryUrl, branches: ['main'], tagFormat: name + '-v${version}', plugins: [componentPlugin(name, expected)],
    dryRun: !expected, ci: false,
  })
  if (!result && expected && git('rev-parse', name + '-v' + expected + '^{commit}') !== git('rev-parse', 'HEAD')) {
    throw Error('Missing component tag after publication')
  }
  return result?.nextRelease
}

async function cli([command, name, expected]) {
  const names = inventory()
  if (command === 'inventory') return console.log(JSON.stringify(names))
  if (command === 'restore-notes') {
    for (const component of names) {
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
    await run(command, name, expected, names, pathToFileURL(snapshot).href)
  } finally {
    rmSync(snapshot, {recursive: true, force: true})
  }
}

async function run(command, name, expected, names, repositoryUrl) {
  if (command === 'record' && names.includes(name) && /^\d+\.\d+\.\d+$/.test(expected)) {
    const tag = name + '-v' + expected
    const result = await release(name, repositoryUrl, expected)
    if (result) {
      // semantic-release wrote a lightweight tag only to the private snapshot.
      // Keep the notes with its source before publishing the tag to GitHub.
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
      execFileSync('git', ['tag', '-f', '-a', '-F', '-', tag, result.gitHead], {input: notes})
    }
    git('-c', 'credential.https://github.com.helper=!gh auth git-credential', 'push', 'origin', 'refs/tags/' + tag)
    ensureNotes(tag)
    return
  }
  if (command !== 'plan') throw Error('Expected inventory, plan or record NAME VERSION')
  const planned = [], builds = []
  for (const component of names) {
    const result = await release(component, repositoryUrl)
    if (!result) continue
    const {version, gitHead, notes} = result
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
