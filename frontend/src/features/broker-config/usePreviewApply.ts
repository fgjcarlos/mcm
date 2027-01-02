import { useCallback, useEffect, useRef, useState } from 'react'
import { authenticatedFetch, isUnauthorizedResponseError } from '../api/client'
import { isMFARejection } from '../mfa/useRecentMFA'

export function errorMessage(body: unknown, fallback: string) {
  if (body && typeof body === 'object' && 'error' in body && typeof body.error === 'string') {
    return body.error
  }
  return fallback
}

function failureMessage(error: unknown) {
  return error instanceof Error ? error.message : 'Could not reach the server.'
}

type Options<Loaded> = {
  token: string
  onLogout: () => void
  onMFARejected?: () => void
  loadPath: string
  loadError: string
  previewPath: string
  applyPath: string
  keepApplyErrorOnPreview?: boolean
  // The callbacks must be stable: they are dependencies of refresh, preview and apply.
  onLoad: (body: Loaded) => void
  /** When set, a 404 or 503 load means "nothing there" instead of an error. */
  onMissing?: () => void
  onRefused?: (body: unknown) => void
}

// usePreviewApply is the load, preview, apply sequence shared by the broker editors.
export function usePreviewApply<Loaded, Preview, Issue>(opts: Options<Loaded>) {
  const { token, onLogout, onMFARejected, loadPath, loadError, previewPath, applyPath, keepApplyErrorOnPreview, onLoad, onMissing, onRefused } = opts
  const [preview, setPreview] = useState<Preview | null>(null)
  const [previewError, setPreviewError] = useState('')
  const [applyError, setApplyError] = useState('')
  const [issues, setIssues] = useState<Issue[]>([])
  const [isLoading, setIsLoading] = useState(true)
  const [isPreviewing, setIsPreviewing] = useState(false)
  const [isApplying, setIsApplying] = useState(false)
  const [applied, setApplied] = useState(false)
  const previewRequestId = useRef(0)
  const applying = useRef(false)

  const refresh = useCallback(async () => {
    setIsLoading(true)
    try {
      const response = await authenticatedFetch(loadPath, { token, onUnauthorized: onLogout })
      if (onMissing && (response.status === 404 || response.status === 503)) {
        onMissing()
        return
      }
      if (!response.ok) {
        const body = await response.json().catch(() => null)
        throw new Error(errorMessage(body, loadError))
      }
      onLoad((await response.json()) as Loaded)
    } catch (error) {
      if (!isUnauthorizedResponseError(error)) setPreviewError(failureMessage(error))
    } finally {
      setIsLoading(false)
    }
  }, [token, onLogout, loadPath, loadError, onLoad, onMissing])

  useEffect(() => {
    void Promise.resolve().then(refresh)
  }, [refresh])

  const sendPreview = useCallback(async (payload: unknown, onResult?: (result: Preview) => void) => {
    const requestId = ++previewRequestId.current
    setPreviewError('')
    if (!keepApplyErrorOnPreview) setApplyError('')
    setIssues([])
    setApplied(false)
    setPreview(null)
    setIsPreviewing(true)
    try {
      const response = await authenticatedFetch(previewPath, {
        token,
        onUnauthorized: onLogout,
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      })
      const body = await response.json().catch(() => null) as Preview | { error?: string; issues?: Issue[] } | null
      if (requestId !== previewRequestId.current) return
      if (!response.ok) {
        const refusal = body as { issues?: Issue[] } | null
        setIssues(refusal && 'issues' in refusal ? refusal.issues ?? [] : [])
        onRefused?.(body)
        setPreviewError(errorMessage(body, 'Preview failed.'))
        return
      }
      setPreview(body as Preview)
      onResult?.(body as Preview)
    } catch (error) {
      if (requestId === previewRequestId.current && !isUnauthorizedResponseError(error)) {
        setPreviewError(failureMessage(error))
      }
    } finally {
      if (requestId === previewRequestId.current) setIsPreviewing(false)
    }
  }, [token, onLogout, previewPath, keepApplyErrorOnPreview, onRefused])

  const reportApplyError = useCallback((error: unknown) => {
    if (isMFARejection(error)) onMFARejected?.()
    if (!isUnauthorizedResponseError(error)) setApplyError(failureMessage(error))
  }, [onMFARejected])

  // Resolves to null when the apply is refused, otherwise to what onSuccess returns.
  const sendApply = useCallback(async <Body, Result>(
    payload: unknown,
    proof: string,
    onSuccess: (body: Body) => Promise<Result>,
    onStart?: () => void,
  ): Promise<Result | null> => {
    if (applying.current || !proof) return null
    applying.current = true
    setIsApplying(true)
    setApplyError('')
    onStart?.()
    try {
      const response = await authenticatedFetch(applyPath, {
        token,
        onUnauthorized: onLogout,
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'X-MCM-MFA': proof },
        body: JSON.stringify(payload),
      })
      const body: unknown = await response.json().catch(() => null)
      if (!response.ok) {
        onRefused?.(body)
        setApplyError(errorMessage(body, 'Apply failed.'))
        return null
      }
      return await onSuccess(body as Body)
    } catch (error) {
      reportApplyError(error)
      return null
    } finally {
      applying.current = false
      setIsApplying(false)
    }
  }, [token, onLogout, applyPath, onRefused, reportApplyError])

  return {
    preview,
    setPreview,
    previewError,
    setPreviewError,
    applyError,
    setApplyError,
    reportApplyError,
    issues,
    setIssues,
    isLoading,
    isPreviewing,
    isApplying,
    applied,
    setApplied,
    refresh,
    sendPreview,
    sendApply,
  }
}
