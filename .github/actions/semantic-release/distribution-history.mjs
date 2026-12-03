// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Filters commits for version bumps and release notes so distribution releases
// reflect changes to the bundle and its installation inputs.

import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { execFileSync } from 'node:child_process'
import { analyzeCommits } from '@semantic-release/commit-analyzer'
import { generateNotes } from '@semantic-release/release-notes-generator'

import { catalogFile, componentCatalog, componentPaths, conventional } from './component-catalog.mjs'

function distributionPaths(cwd) {
  const paths = ['deploy/bases/operators/', 'deploy/bases/controlplane-operator/',
    'hack/ci-distribution-assets.py', ':(glob)releases/*/source-refs.yaml']
  for (const name of componentCatalog(cwd).keys()) paths.push(...componentPaths(name, cwd))
  return [...new Set(paths)]
}

// Use the exact commit list semantic-release supplied (including its channel
// boundaries), checking changes against the inputs used to assemble the bundle.
export function distributionCommits({ cwd, commits }) {
  if (!commits.length) return []
  const input = commits.map(commit => commit.hash).join('\n') + '\n'
  const changed = paths => new Set(execFileSync('git', [
    'diff-tree', '--stdin', '--root', '-r', '-m', '--first-parent',
    '--no-renames', '--no-patch', '--format=%H', '--', ...paths,
  ], { cwd, input, encoding: 'utf8' }).trim().split('\n').filter(Boolean))
  const selected = changed(distributionPaths(cwd))
  const git = (...args) => execFileSync('git', args, { cwd, encoding: 'utf8' }).trim()
  const roster = revision => {
    if (!revision || !git('ls-tree', revision, '--', catalogFile)) return '[]'
    return JSON.stringify(Object.keys(JSON.parse(git('show', revision + ':' + catalogFile)).components).sort())
  }
  // Registering or retiring a component changes the bundle. Editing its
  // initial version only configures future component publications.
  for (const hash of changed([catalogFile])) {
    if (selected.has(hash)) continue
    const parent = git('show', '-s', '--format=%P', hash).split(' ')[0]
    if (roster(hash) !== roster(parent)) selected.add(hash)
  }
  return commits.filter(commit => selected.has(commit.hash))
}

export const distributionHistory = {
  async analyzeCommits({ bootstrap }, context) {
    const bump = await analyzeCommits(conventional, { ...context, commits: distributionCommits(context) })
    // The root marker is v0.0.0. A qualifying change opens the first
    // distribution series at 0.1.0. An empty result still skips publication.
    return bump && bootstrap ? 'minor' : bump
  },
  async generateNotes(_, context) {
    if (context.env.RELEASE_MODE === 'stable' && context.env.CANDIDATE_TAG) {
      // Promotion already verified and downloaded the candidate's notes.
      // Reuse that text even if this branch has different release history.
      return readFileSync(join(context.cwd, 'assets', 'RELEASE_NOTES.md'), 'utf8')
    }
    const notes = await generateNotes(conventional, { ...context, commits: distributionCommits(context) })
    // The first RC already covers changes since stable. Later RCs also
    // need that full history for people upgrading directly from stable.
    if (!context.lastRelease.gitTag?.includes('-rc.')) return notes

    const git = (...args) => execFileSync('git', args, {
      cwd: context.cwd, encoding: 'utf8', maxBuffer: 64 * 1024 * 1024,
    })
    const stable = git('tag', '--merged', context.nextRelease.gitHead, '--sort=-version:refname', '--list', 'v*')
      .split('\n').find(tag => /^v\d+\.\d+\.\d+$/.test(tag))
    if (!stable) throw Error('Missing stable distribution baseline')
    const fields = git('log', '--full-history', '-z', '--format=%H%x00%B',
      stable + '..' + context.nextRelease.gitHead, '--', ...distributionPaths(context.cwd), catalogFile)
      .split('\0')
    const commits = []
    for (let index = 0; index + 1 < fields.length; index += 2) {
      commits.push({ hash: fields[index], message: fields[index + 1].trim() })
    }
    const cumulative = await generateNotes(conventional, {
      ...context, lastRelease: { gitTag: stable }, commits: distributionCommits({ ...context, commits }),
    })
    return '## Since ' + stable + '\n\n' + cumulative + '\n\n## Since ' + context.lastRelease.gitTag + '\n\n' + notes
  },
}
