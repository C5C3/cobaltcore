// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Saves the dry-run version, source commit, and notes so CI can prepare assets
// for the exact distribution release it will publish.

import { execFileSync } from 'node:child_process'
import { appendFileSync, writeFileSync } from 'node:fs'
import semanticRelease from 'semantic-release'
import { releaseSeries } from '../../../release.config.mjs'
import { planComponents } from './distribution-components.mjs'

const env = process.env
const git = (...args) => execFileSync('git', args, { encoding: 'utf8' }).trim()

function stablePlan() {
  const pattern = /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)-rc\.[1-9]\d*$/
  const onSeries = tag => pattern.test(tag) && tag.startsWith('v' + releaseSeries + '.')
  let tag = env.CANDIDATE_TAG
  if (!tag) {
    const tags = git('tag', '--points-at', env.GITHUB_SHA).split('\n').filter(onSeries)
    if (tags.length !== 1) throw Error('Specify the tested candidate_tag for this release series.')
    tag = tags[0]
  }
  if (!onSeries(tag)) throw Error('Expected an RC tag for release/' + releaseSeries)
  const gitHead = git('rev-parse', '--verify', 'refs/tags/' + tag + '^{commit}')
  if (git('merge-base', gitHead, env.GITHUB_SHA) !== gitHead) {
    throw Error(tag + ' is outside the history of release/' + releaseSeries)
  }
  const gitTag = tag.split('-rc.')[0]
  return { candidateTag: tag, nextRelease: { name: gitTag, gitTag, gitHead, version: gitTag.slice(1) } }
}

async function candidatePlan() {
  if (env.CANDIDATE_TAG) throw Error('Use candidate_tag only with stable promotion.')
  const result = await semanticRelease({ dryRun: true })
  if (!result) return
  const { nextRelease, lastRelease } = result
  if (nextRelease.gitHead !== env.GITHUB_SHA) throw Error('Release branch moved')
  const componentReleases = await planComponents(process.cwd(), nextRelease.gitHead, { requireAll: true })
  return { nextRelease, lastRelease, componentReleases }
}

const plan = env.RELEASE_MODE === 'stable' ? stablePlan() : await candidatePlan()
if (plan) {
  const { nextRelease } = plan
  writeFileSync('release-plan.json', JSON.stringify(plan) + '\n')
  appendFileSync(env.GITHUB_OUTPUT, `version=${nextRelease.version}\nsource=${nextRelease.gitHead}\n`)
  appendFileSync(env.GITHUB_STEP_SUMMARY, 'Planned **' + nextRelease.gitTag + '** at `' + nextRelease.gitHead + '`.\n')
}
