import { useState, type FormEvent } from 'react'
import { authenticatedFetch, isForbiddenResponseError, isUnauthorizedResponseError } from '../api/client'
import { can, permissionTitle } from '../auth/permissions'
import { ListControls } from '../lists/ListControls'
import { usePagedList } from '../lists/usePagedList'
import { Plate } from '../ui/primitives'
import { bodyText, fieldHint, fieldLabel, input, leverDanger, leverPrimary, leverSecondary, notice, tableHead, tableRow } from '../ui/styles'
import ACLSourcePanel from './ACLSourcePanel'
import EffectivePermissionsPanel from './EffectivePermissionsPanel'
import { PERMISSION_LABELS, SELECTOR_LABELS, type ACLPermission, type ACLRule, type ACLScope, type ACLSelector } from './types'

export function ACLPanel({ token, onLogout, role = '', onMutationStart, onMutation }: { token: string; onLogout: () => void; role?: string; onMutationStart?: () => number; onMutation?: (mutationID: number) => void }) {
  const canWrite = can(role, 'acl.write')
  const list = usePagedList<ACLRule>({ path: '/api/v1/acls', rowsKey: 'rules', token, onUnauthorized: onLogout, namespace: 'acl', filterParams: { user: 'user', topic: 'topic' } })
  const rules = list.rows
  // Errors of the row actions; the load error is shown by ListControls.
  const [error, setError] = useState('')
  const [showForm, setShowForm] = useState(false)
  const [editRule, setEditRule] = useState<ACLRule | null>(null)
  const [formPrincipal, setFormPrincipal] = useState('')
  const [formTopicFilter, setFormTopicFilter] = useState('')
  const [formPermission, setFormPermission] = useState<ACLPermission>('read')
  const [formSelector, setFormSelector] = useState<ACLSelector>('user')
  const [formScope, setFormScope] = useState<ACLScope>('global')
  const [formListenerID, setFormListenerID] = useState('')
  const [formDescription, setFormDescription] = useState('')
  const [formError, setFormError] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [deleteConfirmId, setDeleteConfirmId] = useState<string | null>(null)
  const fetchRules = list.reload

  const openCreate = () => {
    setEditRule(null)
    setFormPrincipal('')
    setFormTopicFilter('')
    setFormPermission('read')
    setFormSelector('user')
    setFormScope('global')
    setFormListenerID('')
    setFormDescription('')
    setFormError('')
    setShowForm(true)
  }

  const openEdit = (rule: ACLRule) => {
    setEditRule(rule)
    setFormPrincipal(rule.principal)
    setFormTopicFilter(rule.topic_filter)
    setFormPermission(rule.permission)
    setFormSelector(rule.selector ?? 'user')
    setFormScope(rule.scope ?? 'global')
    setFormListenerID(rule.listener_id ?? '')
    setFormDescription(rule.description ?? '')
    setFormError('')
    setShowForm(true)
  }

  const handleSubmit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    if (submitting) return
    setSubmitting(true)
    setFormError('')
    const mutationID = onMutationStart?.() ?? 0
    try {
      const body = JSON.stringify({
        principal: formPrincipal.trim(),
        topic_filter: formTopicFilter.trim(),
        permission: formPermission,
        selector: formSelector,
        scope: formScope,
        listener_id: formScope === 'listener' ? formListenerID.trim() : '',
        description: formDescription.trim(),
      })
      const url = editRule ? `/api/v1/acls/${editRule.id}` : '/api/v1/acls'
      const method = editRule ? 'PUT' : 'POST'
      const response = await authenticatedFetch(url, {
        token,
        onUnauthorized: onLogout,
        method,
        headers: { 'Content-Type': 'application/json' },
        body,
      })
      if (!response.ok) {
        const errBody = (await response.json().catch(() => null)) as { error?: string; details?: string[] } | null
        const details = errBody?.details?.join('; ')
        setFormError(details ?? errBody?.error ?? 'Request failed.')
        return
      }
      setShowForm(false)
      onMutation?.(mutationID)
      fetchRules()
    } catch (err) {
      if (isUnauthorizedResponseError(err)) return
      if (isForbiddenResponseError(err)) { setFormError((err as Error).message); return }
      setFormError('Could not reach the server.')
    } finally {
      setSubmitting(false)
    }
  }

  const handleDelete = async (id: string) => {
    const mutationID = onMutationStart?.() ?? 0
    try {
      const response = await authenticatedFetch(`/api/v1/acls/${id}`, {
        token,
        onUnauthorized: onLogout,
        method: 'DELETE',
      })
      if (!response.ok && response.status !== 204) {
        const errBody = (await response.json().catch(() => null)) as { error?: string } | null
        setError(errBody?.error ?? 'Delete failed.')
        return
      }
      setDeleteConfirmId(null)
      onMutation?.(mutationID)
      fetchRules()
    } catch (err) {
      if (isUnauthorizedResponseError(err)) return
      if (isForbiddenResponseError(err)) { setError((err as Error).message); return }
      setError('Could not reach the server.')
    }
  }

  return (
    <section className="mt-8 space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h3 className="text-lg font-semibold text-enamel-bright">MQTT permissions</h3>
          <p className={`mt-1 max-w-[68ch] ${bodyText}`}>
            These are the permissions Mosquitto grants on a topic; the MCM administrative roles are managed in the
            admin panel.
          </p>
        </div>
        <button
          type="button"
          onClick={openCreate}
          disabled={!canWrite}
          title={!canWrite ? permissionTitle('acl.write') : undefined}
          className={leverSecondary}
        >
          Add Rule
        </button>
      </div>

      {error ? (
        <div className={notice.failed}>{error}</div>
      ) : null}

      {showForm ? (
        <div className="max-w-2xl border-y border-track-strong py-6">
          <h4 className="text-base font-semibold text-enamel-bright">{editRule ? 'Edit rule' : 'New rule'}</h4>
          <form onSubmit={handleSubmit} className="mt-4 space-y-5">
            <label className="block">
              <span className={fieldLabel}>Source</span>
              <select
                value={formSelector}
                onChange={(e) => setFormSelector(e.target.value as ACLSelector)}
                className={`mt-2 w-full ${input}`}
              >
                <option value="user">User &mdash; the rule applies to one MQTT user</option>
                <option value="anonymous">Anonymous &mdash; the rule applies to unauthenticated clients</option>
                <option value="pattern">Pattern &mdash; the rule applies to every client</option>
              </select>
              <span className={`mt-1 block ${fieldHint}`}>
                The native scope of the ACL entry in Mosquitto. A pattern rule may use the <code>%u</code> (username) and
                <code> %c</code> (client id) placeholders, each one on a whole topic level.
              </span>
            </label>
            {formSelector === 'user' ? (
              <label className="block">
                <span className={fieldLabel}>Principal</span>
                <input
                  type="text"
                  required
                  value={formPrincipal}
                  onChange={(e) => setFormPrincipal(e.target.value)}
                  placeholder="mqtt-username"
                  className={`mt-2 w-full ${input}`}
                />
                <span className={`mt-1 block ${fieldHint}`}>Use an MQTT username from the Users panel. MCM renders this as Mosquitto&apos;s <code>user &lt;username&gt;</code> directive.</span>
              </label>
            ) : null}
            <label className="block">
              <span className={fieldLabel}>Topic filter</span>
              <input
                type="text"
                required
                value={formTopicFilter}
                onChange={(e) => setFormTopicFilter(e.target.value)}
                placeholder="sensors/# or device/+/status"
                className={`mt-2 w-full ${input}`}
              />
              <span className={`mt-1 block ${fieldHint}`}>MQTT wildcards: + (single level), # (multi-level, must be last)</span>
            </label>
            <label className="block">
              <span className={fieldLabel}>Permission</span>
              <select
                value={formPermission}
                onChange={(e) => setFormPermission(e.target.value as ACLRule['permission'])}
                className={`mt-2 w-full ${input}`}
              >
                <option value="read">read</option>
                <option value="write">write</option>
                <option value="readwrite">readwrite</option>
                <option value="deny">deny</option>
              </select>
              <span className={`mt-1 block ${fieldHint}`}>
                Mosquitto handles a deny before any grant, so a deny that matches a topic removes the access a broader
                rule would grant.
              </span>
            </label>
            <label className="block">
              <span className={fieldLabel}>ACL file</span>
              <select
                value={formScope}
                onChange={(e) => setFormScope(e.target.value as ACLScope)}
                className={`mt-2 w-full ${input}`}
              >
                <option value="global">Broker-wide &mdash; the rule applies to every listener</option>
                <option value="listener">One listener &mdash; the rule applies to that listener only</option>
              </select>
              <span className={`mt-1 block ${fieldHint}`}>
                A listener with its own ACL file uses only that file, so the other listeners keep the broker-wide rules.
              </span>
            </label>
            {formScope === 'listener' ? (
              <label className="block">
                <span className={fieldLabel}>Listener</span>
                <input
                  type="text"
                  required
                  value={formListenerID}
                  onChange={(e) => setFormListenerID(e.target.value)}
                  placeholder="tls"
                  className={`mt-2 w-full ${input}`}
                />
                <span className={`mt-1 block ${fieldHint}`}>
                  The id of the listener that owns the rule. The listener must declare the ACL file MCM writes for it,
                  otherwise the deploy refuses the scope.
                </span>
              </label>
            ) : null}
            <label className="block">
              <span className={fieldLabel}>Description (optional)</span>
              <input
                type="text"
                value={formDescription}
                onChange={(e) => setFormDescription(e.target.value)}
                placeholder="Short description for audit purposes"
                className={`mt-2 w-full ${input}`}
              />
            </label>
            {formError ? (
              <div className={notice.failed}>{formError}</div>
            ) : null}
            <div className="flex flex-wrap items-center gap-3">
              <button
                type="submit"
                disabled={submitting || !canWrite}
                title={!canWrite ? permissionTitle('acl.write') : undefined}
                className={leverPrimary}
              >
                {submitting ? 'Saving…' : editRule ? 'Update rule' : 'Create rule'}
              </button>
              <button
                type="button"
                onClick={() => setShowForm(false)}
                className={leverSecondary}
              >
                Cancel
              </button>
            </div>
          </form>
        </div>
      ) : null}

      <ListControls list={list} noun={{ one: 'rule', many: 'rules' }} filterFields={[{ key: 'user', label: 'Filter by user' }, { key: 'topic', label: 'Filter by topic' }]} />

      <div className="table-scroll border-y border-track-strong">
        {rules.length === 0 && list.loading ? (
          <p className={`py-6 ${bodyText}`}>Loading rules…</p>
        ) : rules.length === 0 ? (
          list.error ? null : <p className={`py-6 ${bodyText}`}>{list.hasFilters ? 'No ACL rules match the filters.' : 'No ACL rules configured yet.'}</p>
        ) : (
          <table className="w-full min-w-[44rem] text-sm">
            <thead>
              <tr className="border-b border-track-strong">
                <th className={`${tableHead} text-left`}>Source</th>
                <th className={`${tableHead} text-left`}>ACL file</th>
                <th className={`${tableHead} text-left`}>Topic filter</th>
                <th className={`${tableHead} text-left`}>Permission</th>
                <th className={`${tableHead} pr-0 text-right`}>Actions</th>
              </tr>
            </thead>
            <tbody>
              {rules.map((rule) => (
                <tr key={rule.id} className={tableRow}>
                  <td className="py-3 pr-4 text-sm text-enamel">
                    <span className="text-xs text-enamel-muted">{SELECTOR_LABELS[rule.selector ?? 'user']}</span>
                    {rule.principal ? <span className="ml-2 font-mono text-sm text-enamel-bright">{rule.principal}</span> : null}
                  </td>
                  <td className="py-3 pr-4 font-mono text-xs text-enamel-soft">
                    {rule.scope === 'listener' ? rule.listener_id : 'broker-wide'}
                  </td>
                  <td className="py-3 pr-4 font-mono text-sm text-enamel-bright">{rule.topic_filter}</td>
                  <td className="py-3 pr-4">
                    <Plate>{PERMISSION_LABELS[rule.permission]}</Plate>
                  </td>
                  <td className="py-3 text-right">
                    {deleteConfirmId === rule.id ? (
                      <span className="inline-flex items-center gap-2">
                        <span className="text-xs text-enamel-soft">Delete?</span>
                        <button
                          type="button"
                          onClick={() => { void handleDelete(rule.id) }}
                          className={leverDanger}
                        >
                          Confirm
                        </button>
                        <button
                          type="button"
                          onClick={() => setDeleteConfirmId(null)}
                          className={leverSecondary}
                        >
                          Cancel
                        </button>
                      </span>
                    ) : (
                      <span className="inline-flex items-center gap-2">
                        <button
                          type="button"
                          onClick={() => openEdit(rule)}
                          disabled={!canWrite}
                          title={!canWrite ? permissionTitle('acl.write') : undefined}
                          className={leverSecondary}
                        >
                          Edit
                        </button>
                        <button
                          type="button"
                          onClick={() => setDeleteConfirmId(rule.id)}
                          disabled={!canWrite}
                          title={!canWrite ? permissionTitle('acl.write') : undefined}
                          className={leverDanger}
                        >
                          Delete
                        </button>
                      </span>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>

      <ACLSourcePanel token={token} onLogout={onLogout} canWrite={canWrite} onMutationStart={onMutationStart} onMutation={onMutation} />

      <EffectivePermissionsPanel token={token} onLogout={onLogout} />
    </section>
  )
}
