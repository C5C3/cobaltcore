// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Filters commits for version bumps and release notes so distribution releases
// reflect changes to the bundle and its installation inputs.

import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { execFileSync } from 'node:child_process'
import { analyzeCommits } from '@semantic-release/commit-analyzer'
import { generateNotes } from '@semantic-release/release-notes-generator'

// Accept the Conventional Commits bang marker with the Angular preset.
const conventional = { parserOpts: {
  headerPattern: /^(\w*)(?:\((.*)\))?!?: (.*)$/,
  breakingHeaderPattern: /^(\w*)(?:\((.*)\))?!: (.*)$/,
  headerCorrespondence: ['type', 'scope', 'subject'],
} }

const paths = [
  'distribution/', 'deploy/bases/operators/', 'deploy/bases/controlplane-operator/',
  'hack/ci-distribution-assets.py', ':(glob)releases/*/source-refs.yaml',
]

// Use the exact commit list semantic-release supplied (including its channel
// boundaries), checking changes against the inputs used to assemble the bundle.
export function distributionCommits({ cwd, commits }) {
  if (!commits.length) return []
  const hashes = execFileSync('git', [
    'diff-tree', '--stdin', '--root', '-r', '-m', '--first-parent',
    '--no-renames', '--no-patch', '--format=%H', '--',
    ...paths,
  ], { cwd, input: commits.map(commit => commit.hash).join('\n') + '\n', encoding: 'utf8' })
  const selected = new Set(hashes.trim().split('\n'))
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
      stable + '..' + context.nextRelease.gitHead, '--', ...paths)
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
