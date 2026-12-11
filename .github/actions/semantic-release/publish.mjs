// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Publishes the planned GitHub release and verifies uploaded assets by checksum.
// This lets retries finish an interrupted publication with the same assets.

import { execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { readFileSync, readdirSync } from 'node:fs'
import semanticRelease from 'semantic-release'
import semver from 'semver'
import { publish } from '@semantic-release/github'
import { github } from '../../../release.config.mjs'

const { nextRelease, lastRelease, candidateTag } = JSON.parse(readFileSync('release-plan.json', 'utf8'))
const { gitTag, gitHead, version } = nextRelease
const env = process.env
const git = (...args) => execFileSync('git', args, { encoding: 'utf8' }).trim()
const gh = (...args) => execFileSync('gh', args, { encoding: 'utf8' })
const prerelease = env.RELEASE_MODE === 'candidate'
if (!prerelease) {
  if (candidateTag !== env.CANDIDATE_TAG || git('rev-parse', 'refs/tags/' + candidateTag + '^{commit}') !== gitHead) {
    throw new Error('The saved plan differs from the verified release candidate')
  }
  nextRelease.notes = readFileSync('assets/RELEASE_NOTES.md', 'utf8')
}
if (version !== env.EXPECTED_VERSION || gitTag !== 'v' + version || gitHead !== git('rev-parse', 'HEAD') ||
    (prerelease && gitHead !== env.GITHUB_SHA)) {
  throw new Error('The saved release plan differs from the artifacts or the checkout')
}

const tagged = Boolean(git('tag', '--list', gitTag))
if (prerelease && !tagged) {
  // The first attempt lets semantic-release create the tag and the release.
  // verifyRelease checks EXPECTED_VERSION before either becomes visible.
  const result = await semanticRelease()
  if (result?.nextRelease.gitTag !== gitTag) throw new Error('Release branch moved. Dispatch a new release.')
} else {
  // The RC already determines the stable version and commit. Create its
  // stable tag directly so a later commit on the series cannot be released.
  if (!tagged) {
    gh('api', '--method', 'POST', 'repos/{owner}/{repo}/git/refs',
      '-f', 'ref=refs/tags/' + gitTag, '-f', 'sha=' + gitHead)
  } else if (git('rev-parse', 'refs/tags/' + gitTag + '^{commit}') !== gitHead) {
    throw new Error('Release tag moved')
  }
  const newerStable = git('tag', '--list', 'v*').split('\n').some(tag =>
    /^v\d+\.\d+\.\d+$/.test(tag) && semver.gt(tag, version))
  const latest = !prerelease && !newerStable
  const pages = JSON.parse(gh('api', '--paginate', '--slurp', 'repos/{owner}/{repo}/releases?per_page=100'))
  const release = pages.flat().find(item => item.tag_name === gitTag)
  if (!release) {
    // The tag exists. Use the GitHub publisher for both a new stable
    // release and a retry that stopped before the release was created.
    await publish(github, {
      cwd: process.cwd(), env, logger: console, nextRelease, lastRelease,
      branch: { name: gitHead, type: prerelease ? 'prerelease' : 'release', main: latest, prerelease },
      options: { repositoryUrl: env.GITHUB_SERVER_URL + '/' + env.GITHUB_REPOSITORY },
    })
  } else {
    if (release.prerelease !== prerelease) throw new Error('Existing release has a different channel')
    const files = new Map(readdirSync('assets').map(name => [
      name, 'sha256:' + createHash('sha256').update(readFileSync('assets/' + name)).digest('hex'),
    ]))
    for (const asset of release.assets) {
      if (files.get(asset.name) !== asset.digest) throw new Error('Existing asset differs: ' + asset.name)
      files.delete(asset.name)
    }
    // Remaining names are missing uploads. A draft can be completed.
    // A public release may already be in use, so any missing file is an error.
    if (!release.draft && files.size) throw new Error('Published release is missing assets')
    if (release.draft) {
      for (const name of files.keys()) gh('release', 'upload', gitTag, 'assets/' + name)
      gh('release', 'edit', gitTag, '--draft=false', '--latest=' + latest)
    }
  }
}

const published = JSON.parse(gh('release', 'view', gitTag, '--json', 'assets,isDraft,isPrerelease'))
const localFiles = readdirSync('assets')
if (published.isDraft || published.isPrerelease !== (env.RELEASE_MODE === 'candidate') ||
    published.assets.length !== localFiles.length) throw new Error('Published release has unexpected assets or visibility')
for (const name of localFiles) {
  const digest = 'sha256:' + createHash('sha256').update(readFileSync('assets/' + name)).digest('hex')
  if (published.assets.find(asset => asset.name === name)?.digest !== digest) {
    throw new Error('Published asset differs: ' + name)
  }
}
