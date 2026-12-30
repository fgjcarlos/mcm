import { ClientPager } from '../lists/ClientPager'
import { useClientPage } from '../lists/useClientPage'
import { Lamp, Plate, Section } from '../ui/primitives'
import { codeBlock, notice, type LampTone } from '../ui/styles'

export type AuditEvent = {
  id: number
  occurred_at: string
  actor: string
  action: string
  resource_type: string
  resource_id?: string
  result: 'success' | 'failure' | string
  metadata?: Record<string, unknown>
}

const auditEventNoun = { one: 'audit event', many: 'audit events' }

// An audit result: a failed request lights red; a success is a recorded fact, not a verification, so it stays enamel.
const auditTone = (result: string): LampTone => (result === 'success' ? 'neutral' : 'failed')

export function AuditPanel({ events, error }: { events: AuditEvent[]; error: string }) {
  const pager = useClientPage(events)
  return (
    <section className="mt-8">
      <Section
        title="Audit history"
        description="Recent administrative user and ACL mutations."
        aside={<Plate>Read only</Plate>}
      >
        {error ? (
          <div className={`mt-5 ${notice.failed}`}>{error}</div>
        ) : events.length === 0 ? (
          <p className={`mt-5 ${notice.neutral}`}>No audit events recorded yet.</p>
        ) : (
          <div className="mt-5 space-y-4">
          <ClientPager pager={pager} noun={auditEventNoun} />
          <ol className="divide-y divide-track border-y border-track">
            {pager.rows.map(({ item: event }) => (
              <li key={event.id} className="py-4">
                <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
                  <div className="flex flex-wrap items-center gap-3">
                    <Lamp tone={auditTone(event.result)}>{event.result}</Lamp>
                    <span className="font-mono text-sm text-enamel-bright">{event.actor}</span>
                    <Plate>{event.action}</Plate>
                  </div>
                  <time className="font-mono text-xs tabular-nums text-enamel-muted" dateTime={event.occurred_at}>{new Date(event.occurred_at).toLocaleString()}</time>
                </div>
                <p className="mt-2 break-all font-mono text-sm text-enamel">
                  {event.resource_type}{event.resource_id ? ` #${event.resource_id}` : ''}
                </p>
                {event.metadata && Object.keys(event.metadata).length > 0 ? (
                  <pre className={`mt-3 max-h-32 ${codeBlock}`}>{JSON.stringify(event.metadata, null, 2)}</pre>
                ) : null}
              </li>
            ))}
          </ol>
          </div>
        )}
      </Section>
    </section>
  )
}
