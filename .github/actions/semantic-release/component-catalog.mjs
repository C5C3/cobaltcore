// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Shared inventory and release inputs for component and distribution planning.
import { existsSync, readFileSync } from 'node:fs'
import { join } from 'node:path'

export const target = 'target-cluster-access'
export const catalogFile = '.github/actions/semantic-release/components.json'
export const isStableVersion = version => typeof version === 'string' &&
  /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.test(version) &&
  version.split('.').every(part => Number.isSafeInteger(Number(part)))

export function componentCatalog(cwd = '.') {
  const catalog = JSON.parse(readFileSync(join(cwd, catalogFile), 'utf8'))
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
    if (name !== target && !existsSync(join(cwd, `operators/${name.slice(0, -9)}/go.mod`))) {
      throw Error('Missing operator module for ' + name)
    }
    const metadata = readFileSync(join(cwd, chartPath(name), 'Chart.yaml'), 'utf8')
    if (!metadata.split('\n').includes('name: ' + name)) throw Error('Unexpected chart for ' + name)
    versions.set(name, settings.initialVersion ?? catalog.defaultInitialVersion)
  }
  return versions
}

function chartPath(name) {
  return name === target ? 'deploy/bases/' + target : `operators/${name.slice(0, -9)}/helm/${name}`
}

export function componentPaths(name, cwd = '.') {
  // target-cluster-access ships a chart only. Operators also depend on Go,
  // the shared Helm library and the Nix files that build their images.
  if (name === target) return [chartPath(name)]
  const dir = 'operators/' + name.slice(0, -9)
  const module = readFileSync(join(cwd, dir, 'go.mod'), 'utf8')
  const paths = [dir, 'internal/common', 'operators/shared/helm/operator-library', 'flake.nix',
    'flake.lock', 'nix/lib/operator-image.nix', 'nix/lib/static-image.nix', 'nix/lib/image-defaults.nix']
  for (const [, sibling] of module.matchAll(/^replace github\.com\/c5c3\/cobaltcore\/operators\/([a-z0-9-]+) => \.\.\/\1$/gm)) {
    // A local replacement pulls the sibling's API and module dependencies
    // into this build. Its private controller changes stay with the sibling.
    paths.push(`operators/${sibling}/api`, `operators/${sibling}/go.mod`, `operators/${sibling}/go.sum`)
  }
  return paths
}

export const conventional = { parserOpts: {
  headerPattern: /^(\w*)(?:\((.*)\))?!?: (.*)$/,
  breakingHeaderPattern: /^(\w*)(?:\((.*)\))?!: (.*)$/,
  headerCorrespondence: ['type', 'scope', 'subject'],
}}
