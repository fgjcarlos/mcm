import { useCallback, useState } from 'react'
import type {
  Bridge,
  BridgeApplyRequest,
  BridgeApplyResult,
  BridgeIssue,
  BridgePreviewResult,
} from './bridgeTypes'
import { usePreviewApply } from './usePreviewApply'

// useBridges drives the bridge editor (issue #303). It loads the bridge
// connections of the managed configuration, previews the edited set and
// applies the resulting revision.
export function useBridges(opts: { token: string; onLogout: () => void; onMFARejected?: () => void }) {
  const [bridges, setBridges] = useState<Bridge[]>([])
  const [appliedStatus, setAppliedStatus] = useState('')
  const onLoad = useCallback((body: { bridges?: Bridge[] }) => setBridges(body.bridges ?? []), [])
  const onMissing = useCallback(() => setBridges([]), [])
  const {
    preview, setPreview, previewError, applyError, issues, setIssues, isLoading, isPreviewing, isApplying,
    applied, setApplied, refresh, sendPreview, sendApply,
  } = usePreviewApply<{ bridges?: Bridge[] }, BridgePreviewResult, BridgeIssue>({
    ...opts,
    loadPath: '/api/v1/broker/bridges',
    loadError: 'Failed to load bridges.',
    previewPath: '/api/v1/broker/bridges/preview',
    applyPath: '/api/v1/broker/bridges/apply',
    onLoad,
    onMissing,
  })

  const requestPreview = useCallback(
    (desired: Bridge[]) => sendPreview({ bridges: desired }, (result) => setIssues(result.bridge_issues ?? [])),
    [sendPreview, setIssues],
  )

  const apply = useCallback((req: BridgeApplyRequest, proof: string) => sendApply(req, proof, async (result: BridgeApplyResult) => {
    setPreview(null)
    setApplied(true)
    setAppliedStatus(result?.status ?? '')
    await refresh()
    return result
  }), [sendApply, setPreview, setApplied, refresh])

  return {
    bridges,
    preview,
    previewError,
    applyError,
    issues,
    isLoading,
    isPreviewing,
    isApplying,
    applied,
    appliedStatus,
    requestPreview,
    apply,
    refresh,
  }
}
