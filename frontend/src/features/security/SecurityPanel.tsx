import { ClientPager } from '../lists/ClientPager'
import { useClientPage } from '../lists/useClientPage'
import { Fact, Plate, Section } from '../ui/primitives'
import { notice } from '../ui/styles'

export type SecurityEvent = {
  id: number
  category: string
  reason: string
  username?: string
  source_ip?: string
  method?: string
  path?: string
  observed_at: string
}

const securityEventNoun = { one: 'security event', many: 'security events' }

export function SecurityPanel({ events, error }: { events: SecurityEvent[]; error: string }) {
  const pager = useClientPage(events)
  return (
    <section className="mt-8">
      <Section
        title="Audit feed"
        description="Sanitized security events only; passwords, JWTs, and request bodies are never displayed."
        aside={<Plate>Recent</Plate>}
      >
        {error ? (
          <div className={`mt-5 ${notice.failed}`}>{error}</div>
        ) : events.length === 0 ? (
          <p className={`mt-5 ${notice.neutral}`}>No security events recorded yet.</p>
        ) : (
          <div className="mt-5 space-y-4">
          <ClientPager pager={pager} noun={securityEventNoun} />
          <ol className="divide-y divide-track border-y border-track">
            {pager.rows.map(({ item: event }) => (
              <li key={event.id} className="py-4">
                <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="text-sm font-semibold text-enamel-bright">{event.category}</span>
                    <Plate>{event.reason}</Plate>
                  </div>
                  <time className="font-mono text-xs tabular-nums text-enamel-muted" dateTime={event.observed_at}>{new Date(event.observed_at).toLocaleString()}</time>
                </div>
                <dl className="mt-3 grid gap-3 sm:grid-cols-3">
                  <Fact label="User" value={event.username || 'n/a'} />
                  <Fact label="Source IP" value={event.source_ip || 'unknown'} />
                  <Fact label="Endpoint" value={<span className="break-all">{event.method} {event.path}</span>} />
                </dl>
              </li>
            ))}
          </ol>
          </div>
        )}
      </Section>
    </section>
  )
}
