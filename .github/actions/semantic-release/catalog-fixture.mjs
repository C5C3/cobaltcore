// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Exercise the production release CLI with a small catalog in a temporary checkout.
import { copyFileSync, mkdirSync, readFileSync, symlinkSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

export const catalogPath = '.github/actions/semantic-release/components.mjs'
const source = readFileSync(new URL('./components.mjs', import.meta.url), 'utf8')

export function catalogModule({ defaultInitialVersion, components }) {
  return source.replace(/^export const defaultInitialVersion = .*$/m,
    'export const defaultInitialVersion = ' + JSON.stringify(defaultInitialVersion))
    .replace(/^export const components = \{[\s\S]*?^\}/m,
      'export const components = ' + JSON.stringify(components, null, 2))
}

export function installReleaseTools(cwd) {
  const dir = dirname(join(cwd, catalogPath))
  mkdirSync(dir, { recursive: true })
  for (const name of ['distribution-components.mjs', 'distribution-history.mjs', 'preview.mjs']) {
    copyFileSync(new URL(name, import.meta.url), join(dir, name))
  }
  copyFileSync(new URL('../../../release.config.mjs', import.meta.url), join(cwd, 'release.config.mjs'))
  symlinkSync(fileURLToPath(new URL('./node_modules', import.meta.url)), join(dir, 'node_modules'), 'dir')
}
