import { useEffect, useState, type ReactNode } from 'react'
import type { ACLRule } from '../acl/types'
import { authenticatedFetch, isForbiddenResponseError, isUnauthorizedResponseError } from '../api/client'
import { can, permissionTitle } from '../auth/permissions'
import ChangeRoute from '../change-route/ChangeRoute'
import { ListControls } from '../lists/ListControls'
import { usePagedList } from '../lists/usePagedList'
import { isMFARejection, useRecentMFA } from '../mfa/useRecentMFA'
import { deploymentLamp, deploymentStatusLabel } from '../status/deploymentLamp'
import { DiffBlock, Fact, Lamp, Plate, Section } from '../ui/primitives'
import { bodyText, fieldHint, leverPrimary, leverSecondary, notice, tableHead, tableRow } from '../ui/styles'

type Deployment = {
  id: number | string
  status: 'applied' | 'rolled_back' | 'rollback_failed' | string
  message?: string
  created_at: string
}

type ListenerACLFilePreview = {
  listener_id: string
  path: string
  body?: string
  diff?: string
  at_risk_entries?: string[]
  preserved_entries?: string[]
}

type DeployPreview = {
  revision_id: string
  acl_diff: string
  passwd_diff: string
  orphan_rules?: ACLRule[]
  at_risk_entries?: string[]
  preserved_entries?: string[]
  composition_warnings?: string[]
  listener_acl_files?: ListenerACLFilePreview[]
  removed_acl_files?: string[]
  scope_issues?: string[]
  scope_pending_activation?: string[]
  // Counters cover the broker-wide passwd/ACL files only; listener files are listed apart.
  summary?: {
    users_added: number
    users_removed: number
    users_rotated: number
    has_passwd_changes: boolean
    topics_added: number
    topics_removed: number
    has_acl_changes: boolean
  }
  has_changes: boolean
}

export function DeployPanel({ token, onLogout, role = '', onApplyStart, onApplySuccess }: { token: string; onLogout: () => void; role?: string; onApplyStart?: () => number; onApplySuccess?: (mutationWatermark: number) => void }) {
  const mfa = useRecentMFA(token, onLogout)
  const canPreview = can(role, 'deploy.preview')
  const canApply = can(role, 'deploy.apply')
  const [preview, setPreview] = useState<DeployPreview | null>(null)
  const [previewLoading, setPreviewLoading] = useState(false)
  const [previewError, setPreviewError] = useState('')
  const [unavailable, setUnavailable] = useState(false)
  const [applyError, setApplyError] = useState('')
  const history = usePagedList<Deployment>({ path: '/api/v1/deployments', rowsKey: 'deployments', token, onUnauthorized: onLogout, namespace: 'deploy', filterParams: { status: 'status' } })
  const deployments = history.rows
  const scopeBlocked = Boolean(preview?.scope_issues?.length)
  const listenerAtRisk = (preview?.listener_acl_files ?? []).flatMap((file) => (file.at_risk_entries ?? []).map((entry) => ({ listener: file.listener_id, entry })))
  const fetchHistory = history.reload

  // usePagedList reports a failed load without its status, and a 404/422
  // means deploy is not configured on this instance: ask once to tell them apart.
  useEffect(() => {
    if (!history.error) return
    let cancelled = false
    authenticatedFetch('/api/v1/deployments?limit=1', { token, onUnauthorized: onLogout })
      .then((response) => {
        if (!cancelled && (response.status === 404 || response.status === 422)) setUnavailable(true)
      })
      .catch(() => {})
    return () => { cancelled = true }
  }, [history.error, token, onLogout])

  const handlePreview = async () => {
    if (previewLoading) return
    setPreviewLoading(true)
    setPreviewError('')
    // Clearing the preview also drops ChangeRoute's started apply back to Review:
    // a new revision invalidates the confirmation of the previous one.
    setPreview(null)
    try {
      const response = await authenticatedFetch('/api/v1/deployments/preview', {
        token,
        onUnauthorized: onLogout,
        method: 'POST',
      })
      if (response.status === 404 || response.status === 422) {
        setUnavailable(true)
        return
      }
      if (!response.ok) {
        const errBody = (await response.json().catch(() => null)) as { error?: string } | null
        setPreviewError(errBody?.error ?? 'Preview failed.')
        return
      }
      const data = (await response.json()) as DeployPreview
      setPreview(data)
    } catch (err) {
      if (isUnauthorizedResponseError(err)) return
      if (isForbiddenResponseError(err)) { setPreviewError((err as Error).message); return }
      setPreviewError('Could not reach the server.')
    } finally {
      setPreviewLoading(false)
    }
  }

  const handleApply = async (proof: string): Promise<Deployment | null> => {
    if (!preview?.revision_id) {
      setApplyError('Preview revision is missing. Generate a new preview before applying.')
      return null
    }

    const mutationWatermark = onApplyStart?.() ?? 0
    setApplyError('')
    try {
      const response = await authenticatedFetch('/api/v1/deployments/apply', {
        token,
        onUnauthorized: onLogout,
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'X-MCM-MFA': proof },
        body: JSON.stringify({ revision_id: preview.revision_id }),
      })
      if (response.status === 404 || response.status === 422) {
        setUnavailable(true)
        return null
      }
      if (!response.ok) {
        const errBody = (await response.json().catch(() => null)) as { error?: string; details?: string[] } | null
        const details = errBody?.details?.join('; ')
        setApplyError(details ? `${errBody?.error ?? 'Apply failed.'} ${details}` : errBody?.error ?? 'Apply failed.')
        setPreview(null) // the server consumed this revision, even though the apply failed
        return null
      }
      const result = (await response.json()) as Deployment
      setPreview(null)
      // `applied` wrote the config without activation proof: the saved changes are no
      // longer pending a deploy (redeploying would not prove them), so clear the marker.
      if (result.status === 'active_verified' || result.status === 'applied') {
        onApplySuccess?.(mutationWatermark)
      }
      fetchHistory()
      return result
    } catch (err) {
      if (isUnauthorizedResponseError(err)) return null
      if (isMFARejection(err)) mfa.clear()
      // A 403 other than the recent-MFA rejection was answered, so the revision is consumed.
      else if (isForbiddenResponseError(err)) setPreview(null)
      setApplyError(isForbiddenResponseError(err) ? (err as Error).message : 'Could not reach the server.')
      return null
    }
  }

  if (unavailable) {
    return (
      <section className="mt-8">
        <div className={notice.caution}>
          <h3 className="font-semibold text-lamp">Not configured</h3>
          <p className="mt-1">Deploy functionality is not configured on this MCM instance.</p>
        </div>
      </section>
    )
  }

  return (
    <section className="mt-8 space-y-10">
      <Section
        title="Configuration preview"
        description="Generate a diff of pending ACL and password file changes before applying."
        aside={
          <button
            type="button"
            onClick={() => { void handlePreview() }}
            // aria-disabled, not disabled, while generating: a disabled button drops keyboard focus to the body (#359).
            disabled={!canPreview}
            aria-disabled={previewLoading || undefined}
            title={!canPreview ? permissionTitle('deploy.preview') : undefined}
            // The view's one primary lever until a preview with changes hands it to Apply (#359).
            className={preview?.has_changes ? leverSecondary : leverPrimary}
          >
            {previewLoading ? 'Generating…' : 'Preview Changes'}
          </button>
        }
      >
        {previewError ? (
          <div role="alert" className={`mt-5 ${notice.failed}`}>{previewError}</div>
        ) : null}

        {applyError ? (
          <div role="alert" className={`mt-5 ${notice.failed}`}>{applyError}</div>
        ) : null}
        {applyError && !preview ? <p className="mt-2 text-sm text-lamp">Generate a new preview before applying again.</p> : null}

        <div className="mt-5">
        <ChangeRoute hasChanges={Boolean(preview?.has_changes)} reviewKey={preview?.revision_id} mfa={mfa} onApply={handleApply} applyLabel="Apply" disabledReason={!canApply ? `${permissionTitle('deploy.apply')} to apply.` : scopeBlocked ? 'Resolve the listener scope problems before applying.' : undefined}>
        {preview ? (
          <div className="space-y-6">
            {!preview.has_changes && !(preview.orphan_rules?.length) ? (
              <p className={notice.neutral}>No pending changes — configuration is up to date.</p>
            ) : (
              <Section level={4} ruled={false} title="What this deploy covers">
                <p className={`mt-1 max-w-[68ch] ${bodyText}`}>Apply deploys every pending change saved in MCM, including changes saved outside this task.</p>
                <p className={`mt-1 max-w-[68ch] ${bodyText}`}>MCM cannot tell which task or person saved a pending change, so review the whole preview before you confirm.</p>
                {preview.summary ? (
                  <>
                    <dl className="mt-4 grid grid-cols-2 gap-x-6 gap-y-3 border-y border-track py-3 sm:grid-cols-5">
                      {([
                        ['MQTT users added', preview.summary.users_added],
                        ['MQTT users removed', preview.summary.users_removed],
                        ['MQTT users rotated', preview.summary.users_rotated],
                        ['ACL topics added', preview.summary.topics_added],
                        ['ACL topics removed', preview.summary.topics_removed],
                      ] as const).map(([label, count]) => (
                        <Fact key={label} label={label} value={<span className="text-lg tabular-nums">{count}</span>} />
                      ))}
                    </dl>
                    <p className={`mt-2 ${fieldHint}`}>These counts cover the broker-wide password and ACL files. The listener files are listed separately below.</p>
                  </>
                ) : null}
              </Section>
            )}
            {preview.scope_issues?.length ? (
              <PreviewBlock tone="failed" title="Listener scope problems" count={preview.scope_issues.length}>
                <p className={`mt-2 ${bodyText}`}>The listener-scoped rules would never reach the broker. The apply is refused until these are resolved.</p>
                <ul aria-label="Listener scope problems" tabIndex={0} className={`mt-3 space-y-2 font-mono text-xs text-enamel-bright ${reviewScroll}`}>
                  {preview.scope_issues.map((issue) => (
                    <li key={issue} className="break-words">{issue}</li>
                  ))}
                </ul>
                <p className="mt-3 text-sm font-semibold text-danger-text">Apply is disabled: the deploy is refused until the scope problems are resolved.</p>
              </PreviewBlock>
            ) : null}
            {preview.orphan_rules?.length ? (
              <PreviewBlock tone="caution" title="Orphan ACL rules" count={preview.orphan_rules.length}>
                <p className={`mt-2 ${bodyText}`}>These rules reference missing or disabled MQTT users and will be excluded from the rendered Mosquitto ACL file. Delete or reassign them before applying.</p>
                <div role="region" aria-label="Orphan ACL rules" tabIndex={0} className={`mt-3 table-scroll ${reviewScroll}`}>
                  <table className="w-full text-sm">
                    <thead>
                      <tr className="border-b border-track-strong">
                        <th className={`${tableHead} text-left`}>Principal</th>
                        <th className={`${tableHead} text-left`}>Topic filter</th>
                        <th className={`${tableHead} text-left`}>Permission</th>
                      </tr>
                    </thead>
                    <tbody>
                      {preview.orphan_rules.map((rule) => (
                        <tr key={rule.id} className={tableRow}>
                          <td className="break-all py-2 pr-4 font-mono text-enamel-bright">{rule.principal}</td>
                          <td className="break-all py-2 pr-4 font-mono text-enamel">{rule.topic_filter}</td>
                          <td className="py-2 pr-4 font-mono text-enamel-soft">{rule.permission}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              </PreviewBlock>
            ) : null}
            {preview.at_risk_entries?.length ? (
              <PreviewBlock tone="caution" title="Access at risk" count={preview.at_risk_entries.length}>
                <p className={`mt-2 ${bodyText}`}>The current file grants these entries and the rendered one does not. The deploy would drop that access.</p>
                <ul aria-label="Access at risk" tabIndex={0} className={`mt-3 space-y-1 font-mono text-xs text-enamel-bright ${reviewScroll}`}>
                  {preview.at_risk_entries.map((entry) => (
                    <li key={entry} className="break-all">{entry}</li>
                  ))}
                </ul>
              </PreviewBlock>
            ) : null}
            {listenerAtRisk.length ? (
              <PreviewBlock tone="caution" title="Listener access at risk">
                <ul aria-label="Listener access at risk" tabIndex={0} className={`mt-3 space-y-1 font-mono text-xs text-enamel-bright ${reviewScroll}`}>
                  {listenerAtRisk.map(({ listener, entry }) => (
                    <li key={`${listener}|${entry}`} className="break-all">at risk ({listener}): {entry}</li>
                  ))}
                </ul>
              </PreviewBlock>
            ) : null}
            {preview.composition_warnings?.length ? (
              <PreviewBlock tone="caution" title="Composition warnings">
                <ul aria-label="Composition warnings" tabIndex={0} className={`mt-3 space-y-2 text-sm text-enamel ${reviewScroll}`}>
                  {preview.composition_warnings.map((warning) => (
                    <li key={warning} className="break-words">{warning}</li>
                  ))}
                </ul>
              </PreviewBlock>
            ) : null}
            {preview.scope_pending_activation?.length ? (
              <PreviewBlock tone="neutral" title="Pending listener activation" count={preview.scope_pending_activation.length}>
                <p className={`mt-2 ${bodyText}`}>The files of these listeners are written by this deployment. Their rules become active once the listener configuration declares them.</p>
                <ul aria-label="Pending listener activation" tabIndex={0} className={`mt-3 space-y-2 text-sm text-enamel ${reviewScroll}`}>
                  {preview.scope_pending_activation.map((item) => (
                    <li key={item} className="break-words">{item}</li>
                  ))}
                </ul>
              </PreviewBlock>
            ) : null}
            {preview.removed_acl_files?.length ? (
              <PreviewBlock tone="caution" title="Files the deploy would delete">
                <p className={`mt-2 ${bodyText}`}>These listener files lose their last scoped rule, so the deploy removes them.</p>
                <ul aria-label="Files the deploy would delete" tabIndex={0} className={`mt-3 space-y-1 font-mono text-xs text-enamel-bright ${reviewScroll}`}>
                  {preview.removed_acl_files.map((path) => (
                    <li key={path} className="break-all">{path}</li>
                  ))}
                </ul>
              </PreviewBlock>
            ) : null}
            {preview.acl_diff || preview.passwd_diff || preview.preserved_entries?.length || preview.listener_acl_files?.length ? (
              <details className="border-t border-track pt-4">
                <summary className="cursor-pointer text-sm font-semibold text-enamel-bright transition-colors duration-150 hover:text-enamel">Show diffs and file contents</summary>
                <div className="mt-4 space-y-6">
                  {preview.preserved_entries?.length ? (
                    <PreviewBlock tone="neutral" title="Preserved entries" count={preview.preserved_entries.length}>
                      <p className={`mt-2 ${bodyText}`}>These lines of the adopted file survive into the rendered one — nothing of the import is lost.</p>
                      <ul aria-label="Preserved entries" tabIndex={0} className={`mt-3 space-y-1 font-mono text-xs text-enamel-bright ${reviewScroll}`}>
                        {preview.preserved_entries.map((entry) => (
                          <li key={entry} className="break-all">{entry}</li>
                        ))}
                      </ul>
                    </PreviewBlock>
                  ) : null}
                  {preview.listener_acl_files?.length ? <div role="region" aria-label="Listener files" tabIndex={0} className={`space-y-6 ${reviewScroll}`}>{preview.listener_acl_files.map((file) => (
                    <div key={file.path}>
                      <div className="flex flex-wrap items-baseline justify-between gap-3">
                        <h5 className="text-sm font-semibold text-enamel-bright">Listener file — {file.listener_id}</h5>
                        <span className="break-all font-mono text-xs text-enamel-muted">{file.path}</span>
                      </div>
                      <p className={`mt-1 ${bodyText}`}>
                        This listener reads only this file, so its rules apply to that listener alone.
                      </p>
                      {file.diff ? <div className="mt-3"><DiffBlock content={file.diff} /></div> : null}
                    </div>
                  ))}</div> : null}
                  {preview.acl_diff ? (
                    <div>
                      <h5 className="mb-2 text-sm font-semibold text-enamel-bright">ACL diff</h5>
                      <DiffBlock content={preview.acl_diff} />
                    </div>
                  ) : null}
                  {preview.passwd_diff ? (
                    <div>
                      <h5 className="mb-2 text-sm font-semibold text-enamel-bright">Password file diff</h5>
                      <DiffBlock content={preview.passwd_diff} />
                    </div>
                  ) : null}
                </div>
              </details>
            ) : null}
          </div>
        ) : null}
        </ChangeRoute>
        </div>
      </Section>

      <Section title="Deployment history">
        <div className="mt-4">
          <ListControls list={history} noun={{ one: 'deployment', many: 'deployments' }} filterFields={[{ key: 'status', label: 'Filter by status', options: deploymentStatusOptions }]} />
        </div>

        {history.error ? null : deployments.length === 0 && history.loading ? (
          <p className={`mt-4 ${bodyText}`}>Loading history…</p>
        ) : deployments.length === 0 ? (
          <p className={`mt-4 ${bodyText}`}>{history.hasFilters ? 'No deployments match the filter.' : 'No deployments recorded yet.'}</p>
        ) : (
          <div className="mt-4 table-scroll">
          <table className="w-full min-w-[40rem] text-sm">
            <thead>
              <tr className="border-b border-track-strong">
                <th className={`${tableHead} text-left`}>ID</th>
                <th className={`${tableHead} text-left`}>Status</th>
                <th className={`${tableHead} text-left`}>Message</th>
                <th className={`${tableHead} pr-0 text-right`}>Time</th>
              </tr>
            </thead>
            <tbody>
              {deployments.map((dep) => (
                <tr key={dep.id} className={tableRow}>
                  <td className="py-3 pr-4 font-mono text-xs text-enamel-muted">{String(dep.id).slice(0, 8)}</td>
                  <td className="py-3 pr-4">
                    <Lamp tone={deploymentLamp(dep.status)}>{deploymentStatusLabel[dep.status] ?? dep.status}</Lamp>
                  </td>
                  <td className="py-3 pr-4 text-sm text-enamel-soft">{dep.message ?? '—'}</td>
                  <td className="whitespace-nowrap py-3 text-right font-mono text-xs tabular-nums text-enamel-muted">{new Date(dep.created_at).toLocaleString()}</td>
                </tr>
              ))}
            </tbody>
          </table>
          </div>
        )}
      </Section>
    </section>
  )
}

// One block of the deploy preview: a lamp-lit heading with its count on a hairline, no box.
// Deploy review lists stay whole (S3): bounded height with a scroll, never pages.
const reviewScroll = 'max-h-96 overflow-y-auto'

// The block's severity in words next to its lamp: colour never carries it alone (#359).
const previewSeverity = { failed: 'Blocks apply', caution: 'Review before applying', neutral: 'For information' } as const

function PreviewBlock({ tone, title, count, children }: { tone: keyof typeof previewSeverity; title: string; count?: number; children: ReactNode }) {
  return (
    <section className="border-t border-track pt-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-baseline gap-x-3 gap-y-1">
          <h4 className="text-sm font-semibold text-enamel-bright">{title}</h4>
          <Lamp tone={tone}>{previewSeverity[tone]}</Lamp>
        </div>
        {count !== undefined ? <Plate tone={tone === 'caution' ? 'caution' : 'neutral'}>{count}</Plate> : null}
      </div>
      {children}
    </section>
  )
}

// Deployment statuses the history can be filtered by (S10b: exact match).
const deploymentStatusOptions = [
  { value: '', label: 'All statuses' },
  ...['active_verified', 'applied', 'pending_activation', 'failed', 'rolled_back', 'rollback_failed'].map((status) => ({ value: status, label: deploymentStatusLabel[status] })),
]
