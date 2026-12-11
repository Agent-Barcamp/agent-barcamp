// Claude Code refuses a mod's command whose name a skill or command of the
// same plugin already takes, and the whole session.start handler throws with
// it. The names the mod registers must stay free.
//   node --test plugins/test/*.test.ts

import { strict as assert } from 'node:assert'
import { existsSync, readdirSync, readFileSync } from 'node:fs'
import { test } from 'node:test'

const plugin = new URL('../claude-code/', import.meta.url)

function registeredCommands(): string[] {
  const source = readFileSync(new URL('hooks/register.tsx', plugin), 'utf8')
  return [...source.matchAll(/command\.register\(\{\s*name:\s*'([^']+)'/g)].map(m => m[1])
}

function pluginNames(): string[] {
  const names: string[] = []
  const skills = new URL('skills/', plugin)
  if (existsSync(skills)) {
    for (const dir of readdirSync(skills)) {
      const text = readFileSync(new URL(`${dir}/SKILL.md`, skills), 'utf8')
      names.push(/^name:\s*(\S+)/m.exec(text)?.[1] ?? dir)
    }
  }
  const commands = new URL('commands/', plugin)
  if (existsSync(commands)) {
    names.push(...readdirSync(commands).filter(f => f.endsWith('.md')).map(f => f.slice(0, -3)))
  }
  return names
}

test('the mod registers at least one command', () => {
  assert.ok(registeredCommands().length > 0)
})

test("the mod's commands take no name of the plugin's skills or commands", () => {
  const taken = new Set(pluginNames())
  for (const name of registeredCommands()) {
    assert.ok(!taken.has(name), `/${name} is also a skill or command of the plugin`)
  }
})
