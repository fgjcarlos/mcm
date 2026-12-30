import { act, renderHook, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { usePreviewApply } from './usePreviewApply'

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })

function stubFetch(routes: Record<string, () => Response | Promise<Response>>) {
  const mock = vi.fn(async (url: string) => {
    const handler = routes[url]
    if (!handler) throw new Error(`Unhandled fetch: ${url}`)
    return handler()
  })
  vi.stubGlobal('fetch', mock)
  return mock
}

function deferred() {
  let resolve!: (response: Response) => void
  const promise = new Promise<Response>((done) => { resolve = done })
  return { promise, resolve }
}

async function setup(onMissing?: () => void) {
  const spies = { onLogout: vi.fn(), onMFARejected: vi.fn(), onLoad: vi.fn() }
  const view = renderHook(() => usePreviewApply<unknown, { id: string }, string>({
    token: 'token',
    loadPath: '/load',
    loadError: 'Failed to load.',
    previewPath: '/preview',
    applyPath: '/apply',
    onMissing,
    ...spies,
  }))
  await waitFor(() => expect(view.result.current.isLoading).toBe(false))
  return { ...view, ...spies }
}

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('usePreviewApply', () => {
  it('drops a stale preview response', async () => {
    const older = deferred()
    let calls = 0
    stubFetch({
      '/load': () => json({}),
      '/preview': () => (calls++ === 0 ? older.promise : json({ id: 'newer' })),
    })
    const { result } = await setup()
    const onStale = vi.fn()

    let first!: Promise<void>
    act(() => { first = result.current.sendPreview({}, onStale) })
    await act(() => result.current.sendPreview({}))
    await act(async () => {
      older.resolve(json({ error: 'stale', issues: ['stale'] }, 400))
      await first
    })

    expect(result.current.preview).toEqual({ id: 'newer' })
    expect([result.current.previewError, result.current.issues, result.current.isPreviewing]).toEqual(['', [], false])
    expect(onStale).not.toHaveBeenCalled()
  })

  it('reports an MFA rejection and resolves the apply to null', async () => {
    stubFetch({
      '/load': () => json({}),
      '/apply': () => json({ error: 'recent MFA verification required' }, 403),
    })
    const { result, onMFARejected } = await setup()
    const onSuccess = vi.fn()

    let outcome: unknown
    await act(async () => { outcome = await result.current.sendApply({}, 'proof', onSuccess) })

    expect(outcome).toBeNull()
    expect(onSuccess).not.toHaveBeenCalled()
    expect(onMFARejected).toHaveBeenCalledOnce()
    expect(result.current.applyError).toBe('recent MFA verification required')
    expect(result.current.isApplying).toBe(false)
  })

  it('refuses a second apply while one runs, and an apply without a proof', async () => {
    const running = deferred()
    const fetchMock = stubFetch({ '/load': () => json({}), '/apply': () => running.promise })
    const { result } = await setup()
    const onStart = vi.fn()
    const onSuccess = async () => 'done'

    let first!: Promise<string | null>
    let second!: Promise<string | null>
    let unproven!: Promise<string | null>
    act(() => {
      unproven = result.current.sendApply({}, '', onSuccess, onStart)
      first = result.current.sendApply({}, 'proof', onSuccess, onStart)
      second = result.current.sendApply({}, 'proof', onSuccess, onStart)
    })
    await act(async () => { running.resolve(json({})); await first })

    expect([await unproven, await first, await second]).toEqual([null, 'done', null])
    expect(onStart).toHaveBeenCalledOnce()
    expect(fetchMock.mock.calls.filter(([url]) => url === '/apply')).toHaveLength(1)
  })

  it('reports a failed load without calling onLoad', async () => {
    stubFetch({ '/load': () => json({}, 500) })
    const onMissing = vi.fn()
    const { result, onLoad } = await setup(onMissing)

    expect(result.current.previewError).toBe('Failed to load.')
    expect(onLoad).not.toHaveBeenCalled()
    expect(onMissing).not.toHaveBeenCalled()
  })

  it('does not show an unauthorized load', async () => {
    stubFetch({ '/load': () => json({}, 401) })
    const { result, onLogout } = await setup()

    expect(onLogout).toHaveBeenCalled()
    expect(result.current.previewError).toBe('')
  })

  it('keeps the callback identities across renders', async () => {
    const fetchMock = stubFetch({ '/load': () => json({}) })
    const onLogout = () => {}
    const onLoad = () => {}
    const view = renderHook(() => usePreviewApply({
      token: 'token', onLogout, onLoad, loadPath: '/load', loadError: '', previewPath: '/preview', applyPath: '/apply',
    }))
    const { refresh, sendPreview, sendApply } = view.result.current
    await waitFor(() => expect(view.result.current.isLoading).toBe(false))
    view.rerender()

    expect(view.result.current).toMatchObject({ refresh, sendPreview, sendApply })
    expect(fetchMock).toHaveBeenCalledOnce()
  })
})
