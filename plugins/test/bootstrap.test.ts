// The bootstrap script: download, checksum, cache, override. A fake `curl` on
// PATH stands for GitHub, so the test needs no network.
//   node --test plugins/test/*.test.ts

import { strict as assert } from 'node:assert'
import { spawnSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { chmodSync, cpSync, mkdtempSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'

const PLUGINS = new URL('..', import.meta.url).pathname
const ARCH = { x64: 'amd64', arm64: 'arm64' }[process.arch as 'x64' | 'arm64']
const OS = { linux: 'linux', darwin: 'darwin' }[process.platform as 'linux' | 'darwin']

// What the fake release asset prints when run.
const ASSET = '#!/bin/sh\necho "released $*"\n'

/** A copy of a plugin's bin/ and release.json, a fake curl, and a cache. */
function sandbox(plugin: string, sha: string) {
  const root = mkdtempSync(join(tmpdir(), 'barcamp-'))
  cpSync(join(PLUGINS, plugin, 'bin'), join(root, 'plugin', 'bin'), { recursive: true })
  writeFileSync(
    join(root, 'plugin', 'release.json'),
    `{\n  "version": "1.2.3",\n  "sha256": {\n    "${OS}-${ARCH}": "${sha}"\n  }\n}\n`,
  )
  writeFileSync(join(root, 'asset'), ASSET)
  const fakes = join(root, 'fakes')
  cpSync(join(root, 'asset'), join(fakes, 'asset'))
  // curl -fsSL --retry 2 -o <file> <url>: logs the URL, writes the asset.
  writeFileSync(
    join(fakes, 'curl'),
    `#!/bin/sh\nwhile [ "$1" != -o ]; do shift; done\necho "$3" >> "${root}/downloads"\ncp "${fakes}/asset" "$2"\n`,
  )
  chmodSync(join(fakes, 'curl'), 0o755)
  const run = (args: string[], env: Record<string, string> = {}) =>
    spawnSync(join(root, 'plugin', 'bin', 'agent-barcamp'), args, {
      encoding: 'utf8',
      env: {
        PATH: `${fakes}:${process.env.PATH}`,
        HOME: root,
        AGENT_BARCAMP_CACHE: join(root, 'cache'),
        ...env,
      },
    })
  const downloads = () => {
    try {
      return readFileSync(join(root, 'downloads'), 'utf8').trim().split('\n')
    } catch {
      return []
    }
  }
  return { root, run, downloads }
}

const SHA = createHash('sha256').update(ASSET).digest('hex')

for (const plugin of ['claude-code', 'codex']) {
  test(`${plugin}: downloads the pinned release once and runs it`, () => {
    const { run, downloads } = sandbox(plugin, SHA)
    const first = run(['version'])
    assert.equal(first.stdout, 'released version\n', first.stderr)
    assert.deepEqual(downloads(), [
      `https://github.com/Agent-Barcamp/agent-barcamp/releases/download/v1.2.3/agent-barcamp-${OS}-${ARCH}`,
    ])
    assert.equal(run(['version']).stdout, 'released version\n')
    assert.equal(downloads().length, 1)
  })

  test(`${plugin}: refuses a download whose checksum differs`, () => {
    const { run } = sandbox(plugin, 'a'.repeat(64))
    const result = run(['version'])
    assert.equal(result.status, 1)
    assert.match(result.stderr, /checksum mismatch/)
    assert.equal(result.stdout, '')
  })

  test(`${plugin}: a hook never fails the session, even without a release`, () => {
    const { run } = sandbox(plugin, 'unreleased')
    const result = run(['hook', plugin, 'SessionStart'])
    assert.equal(result.status, 0)
    assert.match(result.stderr, /no release/)
  })

  test(`${plugin}: AGENT_BARCAMP_BIN runs a local build`, () => {
    const { root, run, downloads } = sandbox(plugin, 'unreleased')
    const local = join(root, 'local')
    writeFileSync(local, '#!/bin/sh\necho "local $*"\n')
    chmodSync(local, 0o755)
    assert.equal(run(['mcp'], { AGENT_BARCAMP_BIN: local }).stdout, 'local mcp\n')
    assert.deepEqual(downloads(), [])
  })
}

test('both plugins ship the same bootstrap and pin the same release', () => {
  for (const file of ['bin/agent-barcamp', 'release.json']) {
    assert.equal(
      readFileSync(join(PLUGINS, 'codex', file), 'utf8'),
      readFileSync(join(PLUGINS, 'claude-code', file), 'utf8'),
      `${file} differs between the plugins`,
    )
  }
})
