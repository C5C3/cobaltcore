// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Saves the dry-run version, source commit, and notes so CI can prepare assets
// for the exact distribution release it will publish.

import { appendFileSync, writeFileSync } from 'node:fs'
import semanticRelease from 'semantic-release'
import { planComponents } from './distribution-components.mjs'

const result = await semanticRelease({ dryRun: true })
// With no release-worthy distribution commits, leave the version output
// unset. The workflow uses that output to decide whether to prepare assets.
if (result) {
  const { nextRelease, lastRelease } = result
  if (nextRelease.gitHead !== process.env.GITHUB_SHA) throw new Error('Release branch moved')
  const plan = { nextRelease, lastRelease }
  if (process.env.RELEASE_MODE === 'candidate') {
    plan.componentReleases = await planComponents(process.cwd(), nextRelease.gitHead, { requireAll: true })
  }
  writeFileSync('release-plan.json', JSON.stringify(plan) + '\n')
  appendFileSync(process.env.GITHUB_OUTPUT, 'version=' + nextRelease.version + '\n')
  appendFileSync(process.env.GITHUB_STEP_SUMMARY, 'Planned **' + nextRelease.gitTag + '** at `' + nextRelease.gitHead + '`.\n')
}
