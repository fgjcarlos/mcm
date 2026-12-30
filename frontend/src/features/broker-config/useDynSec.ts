import { useCallback, useState } from 'react'
import { authenticatedFetch } from '../api/client'
import type {
  DynSecApplyRequest,
  DynSecApplyResult,
  DynSecDocument,
  DynSecGuard,
  DynSecIssue,
  DynSecPreviewResult,
  DynSecState,
} from './dynsecTypes'
import { errorMessage, usePreviewApply } from './usePreviewApply'

// guardOf reads the guard report of a response body, when it carries one.
function guardOf(body: unknown): DynSecGuard | null {
  if (body && typeof body === 'object' && 'guard' in body) {
    const guard = (body as { guard?: DynSecGuard }).guard
    if (guard && typeof guard === 'object') return guard
  }
  return null
}

// useDynSec drives the dynamic security editor (issue #304). It loads the
// security database of the plugin together with the report of the
// management channel, previews the edited document and applies the
// resulting plan.
export function useDynSec(opts: { token: string; onLogout: () => void; onMFARejected?: () => void }) {
  const { token, onLogout } = opts
  const [state, setState] = useState<DynSecState | null>(null)
  const [adoption, setAdoption] = useState<DynSecPreviewResult | null>(null)
  const [guard, setGuard] = useState<DynSecGuard | null>(null)
  const [isAdopting, setIsAdopting] = useState(false)
  const onLoad = useCallback((body: DynSecState) => {
    setState(body)
    // The guard only means something when the plugin owns the access
    // control of the broker.
    setGuard(body.backend === 'dynamic-security' ? body.guard ?? null : null)
  }, [])
  const onMissing = useCallback(() => setState(null), [])
  // A refused change carries the guard that refused it.
  const onRefused = useCallback((body: unknown) => {
    const reported = guardOf(body)
    if (reported) setGuard(reported)
  }, [])
  const {
    preview, setPreview, previewError, setPreviewError, applyError, setApplyError, reportApplyError, issues,
    isLoading, isPreviewing, isApplying, applied, setApplied, refresh, sendPreview, sendApply,
  } = usePreviewApply<DynSecState, DynSecPreviewResult, DynSecIssue>({
    ...opts,
    loadPath: '/api/v1/broker/dynsec',
    loadError: 'Failed to load the dynamic security state.',
    previewPath: '/api/v1/broker/dynsec/preview',
    applyPath: '/api/v1/broker/dynsec/apply',
    onLoad,
    onMissing,
    onRefused,
  })

  const requestPreview = useCallback(
    (document: DynSecDocument) => sendPreview({ document }, (result) => {
      if (result.guard) setGuard(result.guard)
    }),
    [sendPreview],
  )

  const apply = useCallback((req: DynSecApplyRequest, proof: string) => sendApply(req, proof, async (result: DynSecApplyResult) => {
    setPreview(null)
    setAdoption(null)
    setApplied(true)
    if (result.guard) setGuard(result.guard)
    await refresh()
    return result
  }), [sendApply, setPreview, setApplied, refresh])

  const adopt = useCallback(async (proof: string): Promise<DynSecPreviewResult | null> => {
    if (!proof) return null
    setIsAdopting(true)
    setApplyError('')
    setPreviewError('')
    try {
      const response = await authenticatedFetch('/api/v1/broker/dynsec/adopt', {
        token,
        onUnauthorized: onLogout,
        method: 'POST',
        headers: { 'X-MCM-MFA': proof },
      })
      const body = await response.json().catch(() => null) as DynSecPreviewResult | { error?: string } | null
      if (!response.ok) {
        setApplyError(errorMessage(body, 'The adoption failed.'))
        return null
      }
      const result = body as DynSecPreviewResult
      setAdoption(result)
      if (result.guard) setGuard(result.guard)
      return result
    } catch (error) {
      reportApplyError(error)
      return null
    } finally {
      setIsAdopting(false)
    }
  }, [token, onLogout, reportApplyError, setApplyError, setPreviewError])

  return {
    state,
    preview,
    adoption,
    guard,
    previewError,
    applyError,
    issues,
    isLoading,
    isPreviewing,
    isApplying,
    isAdopting,
    applied,
    requestPreview,
    apply,
    adopt,
    refresh,
  }
}
