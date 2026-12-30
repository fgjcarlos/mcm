import { act, renderHook, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { useBridges } from './useBridges'
import { useDynSec } from './useDynSec'
import { useListeners } from './useListeners'
import { usePlugins } from './usePlugins'
import { useSettings } from './useSettings'

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })
const opts = { token: 'token', onLogout: () => {} }

function stubFetch(routes: Record<string, () => Response | Promise<Response>>) {
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    const handler = routes[`${init?.method ?? 'GET'} ${url}`]
    if (!handler) throw new Error(`Unhandled fetch: ${url}`)
    return handler()
  }))
}

async function loaded<T extends { isLoading: boolean }>(hook: () => T) {
  const view = renderHook(hook)
  await waitFor(() => expect(view.result.current.isLoading).toBe(false))
  return view
}

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('load differences', () => {
  it.each([404, 503])('treats a %i load as empty, except for listeners', async (status) => {
    const missing = () => json({ error: 'not configured' }, status)
    stubFetch({
      'GET /api/v1/broker/bridges': missing,
      'GET /api/v1/broker/plugins': missing,
      'GET /api/v1/broker/settings': missing,
      'GET /api/v1/broker/dynsec': missing,
      'GET /api/v1/listeners': missing,
    })

    const bridges = await loaded(() => useBridges(opts))
    const plugins = await loaded(() => usePlugins(opts))
    const settings = await loaded(() => useSettings(opts))
    const dynsec = await loaded(() => useDynSec(opts))
    const listeners = await loaded(() => useListeners(opts))

    expect([bridges.result.current.bridges, bridges.result.current.previewError]).toEqual([[], ''])
    expect([plugins.result.current.plugins, plugins.result.current.previewError]).toEqual([null, ''])
    expect([settings.result.current.settings, settings.result.current.previewError]).toEqual([null, ''])
    expect([dynsec.result.current.state, dynsec.result.current.previewError]).toEqual([null, ''])
    expect(listeners.result.current.previewError).toBe('not configured')
  })
})

describe('preview differences', () => {
  it('copies bridge_issues from a successful preview for bridges only', async () => {
    const found = [{ kind: 'topic', message: 'overlap' }]
    const result = () => json({ revision_id: 'r1', bridge_issues: found, issues: found })
    stubFetch({
      'GET /api/v1/broker/bridges': () => json({}),
      'GET /api/v1/broker/plugins': () => json({}),
      'POST /api/v1/broker/bridges/preview': result,
      'POST /api/v1/broker/plugins/preview': result,
    })

    const bridges = await loaded(() => useBridges(opts))
    const plugins = await loaded(() => usePlugins(opts))
    await act(() => bridges.result.current.requestPreview([]))
    await act(() => plugins.result.current.requestPreview([]))

    expect(bridges.result.current.issues).toEqual(found)
    expect(plugins.result.current.issues).toEqual([])
  })

  it('keeps previewedSpecs and applyError across a new listener preview, and exposes no isPreviewing', async () => {
    let previews = 0
    stubFetch({
      'GET /api/v1/listeners': () => json({ specs: [] }),
      'POST /api/v1/listeners/preview': () => (previews++ === 1 ? json({ error: 'refused' }, 400) : json({ revision_id: 'r1' })),
      'POST /api/v1/listeners/apply': () => json({ error: 'apply refused' }, 500),
    })
    const listeners = await loaded(() => useListeners(opts))
    const specs = [{ ID: 'mqtt', Port: 1883, Bind: '0.0.0.0', Protocols: ['mqtt'] }]

    await act(() => listeners.result.current.requestPreview(specs))
    await act(async () => { await listeners.result.current.apply({ revision_id: 'r1', confirm: true }, 'proof') })
    await act(() => listeners.result.current.requestPreview([]))

    expect(listeners.result.current.previewedSpecs).toBe(specs)
    expect(listeners.result.current.preview).toBeNull()
    expect(listeners.result.current.applyError).toBe('apply refused')
    expect('isPreviewing' in listeners.result.current).toBe(false)
  })

  it('clears applyError on a new preview for the other four', async () => {
    const refused = () => json({ error: 'apply refused' }, 500)
    const ok = () => json({})
    stubFetch({
      'GET /api/v1/broker/bridges': ok,
      'GET /api/v1/broker/plugins': ok,
      'GET /api/v1/broker/settings': ok,
      'GET /api/v1/broker/dynsec': ok,
      'POST /api/v1/broker/bridges/preview': ok,
      'POST /api/v1/broker/plugins/preview': ok,
      'POST /api/v1/broker/settings/preview': ok,
      'POST /api/v1/broker/dynsec/preview': ok,
      'POST /api/v1/broker/bridges/apply': refused,
      'POST /api/v1/broker/plugins/apply': refused,
      'POST /api/v1/broker/config/apply': refused,
      'POST /api/v1/broker/dynsec/apply': refused,
    })
    const views = [
      await loaded(() => useBridges(opts)),
      await loaded(() => usePlugins(opts)),
      await loaded(() => useSettings(opts)),
      await loaded(() => useDynSec(opts)),
    ]

    for (const { result } of views) {
      await act(async () => { await result.current.apply({} as never, 'proof') })
      expect(result.current.applyError).toBe('apply refused')
      await act(() => result.current.requestPreview({} as never))
      expect(result.current.applyError).toBe('')
    }
  })
})

describe('apply differences', () => {
  it('refreshes and drops the preview only when the listener apply applied', async () => {
    let loads = 0
    let applies = 0
    stubFetch({
      'GET /api/v1/listeners': () => { loads++; return json({ specs: [] }) },
      'POST /api/v1/listeners/preview': () => json({ revision_id: 'r1' }),
      'POST /api/v1/listeners/apply': () => (applies++ === 0 ? json({ revision_id: 'r1', applied: false }) : json({ error: 'boom' }, 500)),
    })
    const listeners = await loaded(() => useListeners(opts))
    await act(() => listeners.result.current.requestPreview([]))

    await act(async () => { await listeners.result.current.apply({ revision_id: 'r1', confirm: true }, 'proof') })
    expect(listeners.result.current.applyResult).toEqual({ revision_id: 'r1', applied: false })
    expect(listeners.result.current.preview).not.toBeNull()
    expect(loads).toBe(1)

    // a new apply drops the previous result before it knows the outcome
    await act(async () => { await listeners.result.current.apply({ revision_id: 'r1', confirm: true }, 'proof') })
    expect(listeners.result.current.applyResult).toBeNull()
  })

  it('returns booleans from the settings apply and clears applyResult on a new preview', async () => {
    let applies = 0
    stubFetch({
      'GET /api/v1/broker/settings': () => json({}),
      'POST /api/v1/broker/config/apply': () => (applies++ === 0 ? json({}) : json({ error: 'boom' }, 500)),
      'POST /api/v1/broker/settings/preview': () => json({ revision_id: 'r2' }),
    })
    const settings = await loaded(() => useSettings(opts))
    const req = { revision_id: 'r1' } as never
    const outcomes: boolean[] = []

    await act(async () => { outcomes.push(await settings.result.current.apply(req, 'proof')) })
    expect(settings.result.current.applyResult).toEqual({ status: 'unknown' })
    await act(async () => { outcomes.push(await settings.result.current.apply(req, 'proof')) })
    expect(settings.result.current.applyResult).toEqual({ status: 'unknown' })
    await act(async () => { outcomes.push(await settings.result.current.apply(req, '')) })
    expect(outcomes).toEqual([true, false, false])

    await act(() => settings.result.current.requestPreview({} as never))
    expect(settings.result.current.applyResult).toBeNull()
    expect(settings.result.current.applied).toBe(false)
  })

  it('keeps the dynsec guard reported by a refused apply', async () => {
    const guard = { ok: false }
    stubFetch({
      'GET /api/v1/broker/dynsec': () => json({ backend: 'none' }),
      'POST /api/v1/broker/dynsec/apply': () => json({ error: 'locked out', guard }, 409),
    })
    const dynsec = await loaded(() => useDynSec(opts))

    await act(async () => { await dynsec.result.current.apply({ plan_id: 'p1' }, 'proof') })

    expect(dynsec.result.current.guard).toEqual(guard)
    expect(dynsec.result.current.applyError).toBe('locked out')
  })
})
