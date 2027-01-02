import { useCallback, useState } from 'react'
import type {
  BrokerSettings,
  SettingsApplyRequest,
  SettingsDocument,
  SettingsIssue,
  SettingsPreview,
  SettingsApplyResult,
} from './settingsTypes'
import { usePreviewApply } from './usePreviewApply'

// useSettings drives the broker settings editor (issue #302). It loads the
// current settings together with the catalog description of the form,
// previews the edited document and applies the resulting revision through
// the shared broker-config apply endpoint.
export function useSettings(opts: { token: string; onLogout: () => void; onMFARejected?: () => void }) {
  const [settings, setSettings] = useState<BrokerSettings | null>(null)
  const [applyResult, setApplyResult] = useState<SettingsApplyResult | null>(null)
  const onMissing = useCallback(() => setSettings(null), [])
  const {
    preview, setPreview, previewError, applyError, issues, isLoading, isPreviewing, isApplying,
    applied, setApplied, refresh, sendPreview, sendApply,
  } = usePreviewApply<BrokerSettings, SettingsPreview, SettingsIssue>({
    ...opts,
    loadPath: '/api/v1/broker/settings',
    loadError: 'Failed to load broker settings.',
    previewPath: '/api/v1/broker/settings/preview',
    applyPath: '/api/v1/broker/config/apply',
    onLoad: setSettings,
    onMissing,
  })

  const requestPreview = useCallback((document: SettingsDocument) => {
    setApplyResult(null)
    return sendPreview(document)
  }, [sendPreview])

  const apply = useCallback(async (req: SettingsApplyRequest, proof: string): Promise<boolean> => {
    const ok = await sendApply(req, proof, async (body: { status?: string } | null) => {
      setPreview(null)
      setApplyResult({ status: typeof body?.status === 'string' ? body.status : 'unknown' })
      setApplied(true)
      await refresh()
      return true
    })
    return ok ?? false
  }, [sendApply, setPreview, setApplied, refresh])

  return {
    settings,
    preview,
    previewError,
    applyError,
    issues,
    isLoading,
    isPreviewing,
    isApplying,
    applied,
    applyResult,
    requestPreview,
    apply,
    refresh,
  }
}
