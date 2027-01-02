import { useCallback, useState } from 'react'
import type {
  Plugin,
  PluginApplyRequest,
  PluginApplyResult,
  PluginIssue,
  PluginPreviewResult,
  PluginsResponse,
} from './pluginTypes'
import { usePreviewApply } from './usePreviewApply'

// usePlugins drives the plugin editor (issue #304). It loads the catalog of
// the plugins MCM supports for the broker version together with the plugins
// the broker loads, previews the edited document and applies the resulting
// revision.
export function usePlugins(opts: { token: string; onLogout: () => void; onMFARejected?: () => void }) {
  const [plugins, setPlugins] = useState<PluginsResponse | null>(null)
  const [appliedStatus, setAppliedStatus] = useState('')
  const onMissing = useCallback(() => setPlugins(null), [])
  const {
    preview, setPreview, previewError, applyError, issues, isLoading, isPreviewing, isApplying,
    applied, setApplied, refresh, sendPreview, sendApply,
  } = usePreviewApply<PluginsResponse, PluginPreviewResult, PluginIssue>({
    ...opts,
    loadPath: '/api/v1/broker/plugins',
    loadError: 'Failed to load the plugins.',
    previewPath: '/api/v1/broker/plugins/preview',
    applyPath: '/api/v1/broker/plugins/apply',
    onLoad: setPlugins,
    onMissing,
  })

  const requestPreview = useCallback(
    (desired: Plugin[]) => sendPreview({ plugins: desired }),
    [sendPreview],
  )

  const apply = useCallback((req: PluginApplyRequest, proof: string) => sendApply(req, proof, async (result: PluginApplyResult) => {
    setPreview(null)
    setApplied(true)
    setAppliedStatus(result?.status ?? '')
    await refresh()
    return result
  }), [sendApply, setPreview, setApplied, refresh])

  return {
    plugins,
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
