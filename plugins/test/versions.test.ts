// Claude Code and Codex update an installed plugin only when its manifest
// version changes, so each manifest carries the release its launcher pins.
//   node --test plugins/test/*.test.ts

import { strict as assert } from 'node:assert'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'

const json = (path: string) => JSON.parse(readFileSync(new URL(path, import.meta.url), 'utf8'))

for (const [plugin, manifest] of [
  ['claude-code', '.claude-plugin/plugin.json'],
  ['codex', '.codex-plugin/plugin.json'],
]) {
  test(`the ${plugin} manifest's version is the pinned release`, () => {
    assert.equal(json(`../${plugin}/${manifest}`).version, json(`../${plugin}/release.json`).version)
  })
}
