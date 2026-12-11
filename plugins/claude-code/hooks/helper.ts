// The helper API over its Unix socket (docs/api.md, Helper API). The mod
// talks to nothing else.

import type { EngineInterface } from 'claude-code'

/** What a call came to: `absent` when nothing listens on the socket. */
export type Reply<T> =
  | { kind: 'ok'; data: T }
  | { kind: 'absent' }
  | { kind: 'failed'; status: number; message: string }

/**
 * The socket's path: `AGENT_BARCAMP_SOCKET` when set, else the helper's own
 * default for this system.
 */
export async function socketPath($: EngineInterface): Promise<string> {
  const override = await $.env.get('AGENT_BARCAMP_SOCKET')
  if (override) return override
  const home = (await $.env.get('HOME')) ?? ''
  const { sysname } = await $.session.machine()
  if (sysname === 'Darwin') {
    return `${home}/Library/Application Support/agent-barcamp/agent.sock`
  }
  const runtime = await $.env.get('XDG_RUNTIME_DIR')
  return runtime
    ? `${runtime}/agent-barcamp/agent.sock`
    : `${home}/.local/state/agent-barcamp/agent.sock`
}

/**
 * The workstation settings the helper reads (its config directory, as Go's
 * os.UserConfigDir names it), where the person's switches live.
 */
export async function settingsPath($: EngineInterface): Promise<string> {
  const home = (await $.env.get('HOME')) ?? ''
  const { sysname } = await $.session.machine()
  if (sysname === 'Darwin') return `${home}/Library/Application Support/agent-barcamp/config.json`
  const config = await $.env.get('XDG_CONFIG_HOME')
  return `${config && config.startsWith('/') ? config : `${home}/.config`}/agent-barcamp/config.json`
}

export type Helper = {
  call: <T>(method: string, path: string, body?: unknown) => Promise<Reply<T>>
}

/** A client bound to the socket; `path` is `/v1/...`. */
export function helper($: EngineInterface, socket: string): Helper {
  return {
    async call<T>(method: string, path: string, body?: unknown): Promise<Reply<T>> {
      let response
      try {
        response = await $.http.fetch(`http://agent-barcamp${path}`, {
          method,
          socketPath: socket,
          headers: body === undefined ? {} : { 'content-type': 'application/json' },
          body: body === undefined ? undefined : JSON.stringify(body),
        })
      } catch {
        return { kind: 'absent' }
      }
      if (!response.ok) {
        return { kind: 'failed', status: response.status, message: errorMessage(response.text, response.status) }
      }
      if (response.text === '') return { kind: 'ok', data: undefined as T }
      try {
        return { kind: 'ok', data: JSON.parse(response.text) as T }
      } catch {
        return { kind: 'failed', status: response.status, message: 'not JSON' }
      }
    },
  }
}

/**
 * An `api.Error` body's message, else the text it came with, else a plain
 * cause from the status with what to do: an empty 404 is a route an older
 * helper does not have.
 */
function errorMessage(text: string, status: number): string {
  try {
    const parsed = JSON.parse(text) as { message?: unknown; code?: unknown }
    if (typeof parsed.message === 'string' && parsed.message !== '') return parsed.message
    if (typeof parsed.code === 'string') return parsed.code
  } catch {
    // not an api.Error
  }
  const said = text.trim().slice(0, 200)
  if (said !== '') return said
  if (status === 404) return 'the helper does not offer this; it may be older than the plugin. Start a new session to update it'
  if (status >= 500) return 'the helper or the server failed; try again in a moment'
  return `the helper refused it (status ${status})`
}

export const enc = encodeURIComponent
