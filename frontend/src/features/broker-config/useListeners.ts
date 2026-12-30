import { useCallback, useState } from 'react'
import type { ListenerApplyRequest, ListenerApplyResult, ListenerListResponse, ListenerPreviewResult, ListenerSpec } from './types'
import { usePreviewApply } from './usePreviewApply'

type ListenerIssue = NonNullable<ListenerPreviewResult['issues']>[number]

export function useListeners(opts: { token: string; onLogout: () => void; onMFARejected?: () => void }) {
  const [listeners, setListeners] = useState<ListenerSpec[]>([])
  const [composeHostPorts, setComposeHostPorts] = useState<number[]>([])
  const [applyUnavailableReason, setApplyUnavailableReason] = useState('')
  const [applyResult, setApplyResult] = useState<ListenerApplyResult | null>(null)
  const [previewedSpecs, setPreviewedSpecs] = useState<ListenerSpec[] | null>(null)
  const onLoad = useCallback((body: ListenerListResponse) => {
    setListeners(body.specs ?? [])
    setComposeHostPorts(body.compose_host_ports ?? [])
    setApplyUnavailableReason(body.apply_unavailable_reason ?? '')
  }, [])
  const {
    preview, setPreview, previewError, applyError, issues, setIssues, isLoading, isApplying,
    refresh, sendPreview, sendApply,
  } = usePreviewApply<ListenerListResponse, ListenerPreviewResult, ListenerIssue>({
    ...opts,
    loadPath: '/api/v1/listeners',
    loadError: 'Failed to load listeners.',
    previewPath: '/api/v1/listeners/preview',
    applyPath: '/api/v1/listeners/apply',
    keepApplyErrorOnPreview: true,
    onLoad,
  })

  const requestPreview = useCallback((specs: ListenerSpec[], confirm = false) => {
    setApplyResult(null)
    return sendPreview({ specs, confirm }, (result) => {
      setPreviewedSpecs(specs)
      setIssues(result.issues ?? [])
    })
  }, [sendPreview, setIssues])

  const apply = useCallback((req: ListenerApplyRequest, proof: string) => sendApply(req, proof, async (result: ListenerApplyResult) => {
    setApplyResult(result)
    if (result.applied) {
      setPreview(null)
      await refresh()
    }
    return result
  }, () => setApplyResult(null)), [sendApply, setPreview, refresh])

  return {
    listeners,
    composeHostPorts,
    applyUnavailableReason,
    preview,
    previewedSpecs,
    isApplying,
    previewError,
    applyError,
    isLoading,
    requestPreview,
    apply,
    refresh,
    issues,
    applyResult,
  }
}
