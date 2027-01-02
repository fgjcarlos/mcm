import { useEffect, useState } from 'react'
import { authenticatedFetch, isUnauthorizedResponseError } from '../api/client'
import { HotspotCard, WidgetFact } from '../dashboard/widgets'
import { ClientPager } from '../lists/ClientPager'
import { useClientPage } from '../lists/useClientPage'
import { SeverityBadge } from '../live-feed/SeverityBadge'
import { Fact, Lamp, Section } from '../ui/primitives'
import { bodyText, fieldHint, fieldLabel, input, notice, select, type LampTone } from '../ui/styles'
import { defaultClientNote, type BrokerLog, type BrokerTrafficMetrics } from './useBrokerStream'

type DiagnosticsTraffic = BrokerTrafficMetrics
type DiagnosticsLogEntry = { observed_at: string; severity: BrokerLog['severity']; kind: string; client_id?: string; topic?: string; message: string }
type DiagnosticsPayload = {
  sources?: {
    observed_traffic?: DiagnosticsTraffic
    mcm_events?: { status_events: number; topic_messages: number; event_subscribers: number; last_message_at: string | null; note: string }
    broker_logs?: { available: boolean; reason: string; entries: DiagnosticsLogEntry[]; severity_counts: Record<string, number>; limits: { max_entries: number; max_entries_per_read: number; max_message_bytes: number; max_age_seconds: number }; note: string }
    internal_metrics?: { endpoint: string; format: string; counters: Record<string, number>; note: string }
  }
  broker_sys?: { available: boolean; reason: string; metrics: Record<string, { value: string; observed_at: string }>; note: string }
  diagnostics?: {
    tcp?: { status: string; address: string; latency_ms: number; error: string }
    tls?: { status: string; version: string; cipher: string; error: string }
    mqtt?: { status: string; client_id: string; subscriptions: string[]; error: string }
  }
}

const brokerLogEntryNoun = { one: 'broker log entry', many: 'broker log entries' }
const counterNoun = { one: 'counter', many: 'counters' }
const sysMetricNoun = { one: '$SYS metric', many: '$SYS metrics' }

export function BrokerDiagnosticsPanel({ token, onLogout }: { token: string; onLogout: () => void }) {
  const [severity, setSeverity] = useState('')
  const [limit, setLimit] = useState('')
  const [data, setData] = useState<DiagnosticsPayload | null>(null)
  const [error, setError] = useState('')
  useEffect(() => {
    const query = new URLSearchParams()
    if (severity) query.set('severity', severity)
    if (limit) query.set('limit', limit)
    let cancelled = false
    authenticatedFetch(`/api/v1/broker/diagnostics${query.size ? `?${query}` : ''}`, { token, onUnauthorized: onLogout })
      .then(async (response) => { if (!response.ok) throw new Error('Failed to load broker diagnostics.'); return response.json() as Promise<DiagnosticsPayload> })
      .then((body) => { if (!cancelled) { setData(body); setError('') } })
      .catch((cause: Error) => { if (!cancelled && !isUnauthorizedResponseError(cause)) setError(cause.message) })
    return () => { cancelled = true }
  }, [token, onLogout, severity, limit])

  const sources = data?.sources
  const traffic = sources?.observed_traffic
  const mcm = sources?.mcm_events
  const logs = sources?.broker_logs
  const internal = sources?.internal_metrics
  const sys = data?.broker_sys
  const logPager = useClientPage(logs?.entries ?? [], { pageSize: 25 })
  const counterPager = useClientPage(Object.entries(internal?.counters ?? {}), { pageSize: 25, match: ([name], query) => name.toLowerCase().includes(query) })
  const sysPager = useClientPage(Object.entries(sys?.metrics ?? {}), { pageSize: 25, match: ([topic], query) => topic.toLowerCase().includes(query) })
  const loading = <p className={`mt-3 ${bodyText}`}>Loading…</p>
  return <section className="mt-8 space-y-8">
    <Section title="Broker diagnostics">
      <div className="mt-3 flex flex-wrap items-end gap-4">
        <label className="flex flex-col gap-2"><span className={fieldLabel}>Minimum severity</span><select aria-label="Minimum severity" value={severity} onChange={(e) => setSeverity(e.target.value)} className={select}><option value="">Server default</option>{['debug','info','warning','error'].map((v) => <option key={v}>{v}</option>)}</select></label>
        <label className="flex flex-col gap-2"><span className={fieldLabel}>Entry limit</span><input aria-label="Entry limit" type="number" min="1" max="200" value={limit} onChange={(e) => setLimit(e.target.value === '' ? '' : String(Math.min(200, Math.max(1, Number(e.target.value)))))} className={`${input} w-28 font-mono`} placeholder="Default" /></label>
      </div>
      {error ? <p role="alert" className={`mt-4 ${notice.failed}`}>{error}</p> : null}
    </Section>
    <div className="grid gap-x-8 gap-y-8 border-t border-track pt-6 lg:grid-cols-2">
      <Section title="Observed traffic" ruled={false}>
        {traffic ? <>
          <p className={`mt-1 ${fieldHint}`}>Observed sample, not a complete broker inventory.</p>
          <dl className="mt-3 grid gap-3 sm:grid-cols-3"><WidgetFact label="Messages in window" value={String(traffic.message_count)} /><WidgetFact label="Window" value={`${traffic.window_seconds} seconds`} /><WidgetFact label="Rate" value={`${traffic.message_rate_per_minute.toFixed(1)} msg/min`} /></dl>
          <div className="mt-4 grid gap-6 xl:grid-cols-2"><HotspotCard title="Top topics" level={4} ruled={false} empty="No topic activity in the observed window." items={traffic.top_topics} />
            <div className={notice.neutral}><p className="font-semibold text-enamel">Client identity is not part of observed traffic</p><p className="mt-1">{traffic.top_clients_note || defaultClientNote}</p></div>
          </div>
        </> : loading}
      </Section>
      <Section title="MCM events" ruled={false}>
        {mcm ? <><dl className="mt-3 grid gap-3 sm:grid-cols-2"><WidgetFact label="Status events" value={String(mcm.status_events)} /><WidgetFact label="Topic messages" value={String(mcm.topic_messages)} /><WidgetFact label="Event subscribers" value={String(mcm.event_subscribers)} /><WidgetFact label="Last message at" value={mcm.last_message_at ? new Date(mcm.last_message_at).toLocaleString() : 'None yet'} /></dl><p className={`mt-3 ${fieldHint}`}>{mcm.note}</p></> : loading}
      </Section>
      <Section title="Broker logs" ruled={false}>
        {logs ? <>
          <dl className="mt-3 grid gap-3 sm:grid-cols-2"><WidgetFact label="Availability" value={logs.available ? 'Available' : 'Unavailable'} />{logs.available ? null : <WidgetFact label="Reason" value={logs.reason || 'No reason provided.'} />}{Object.entries(logs.severity_counts).map(([name, count]) => <WidgetFact key={name} label={`${name} entries`} value={String(count)} />)}</dl>
          <h5 className="mt-4 text-xs font-semibold text-enamel-soft">Effective limits</h5>
          <dl className="mt-2 grid gap-3 sm:grid-cols-2"><WidgetFact label="Max entries" value={String(logs.limits.max_entries)} /><WidgetFact label="Max entries per read" value={String(logs.limits.max_entries_per_read)} /><WidgetFact label="Max message bytes" value={String(logs.limits.max_message_bytes)} /><WidgetFact label="Max age" value={`${logs.limits.max_age_seconds} seconds`} /></dl>
          <p className={`mt-3 ${fieldHint}`}>{logs.note}</p>
          {logs.available ? <div className="mt-4 space-y-4">{logs.entries.length ? <><ClientPager pager={logPager} noun={brokerLogEntryNoun} /><div className="divide-y divide-track border-y border-track">{logPager.rows.map(({ item: entry, index }) => <article key={`${entry.observed_at}-${index}`} className="py-3">
            <div className="flex flex-wrap items-center gap-3"><time dateTime={entry.observed_at} className="font-mono text-xs tabular-nums text-enamel-muted">{new Date(entry.observed_at).toLocaleString()}</time><SeverityBadge severity={entry.severity} /><span className="font-mono text-xs text-enamel">{entry.kind}</span></div>
            {entry.client_id ? <p className="mt-2 text-xs text-enamel-soft">Client ID (broker-sourced): <span className="font-mono text-enamel-bright">{entry.client_id}</span></p> : null}
            {entry.topic ? <p className="mt-1 break-all text-xs text-enamel-soft">Topic: <span className="font-mono text-enamel-bright">{entry.topic}</span></p> : null}
            <p className="mt-2 whitespace-pre-wrap break-words font-mono text-xs leading-5 text-enamel-bright">{entry.message}</p>
          </article>)}</div></> : <p className={bodyText}>No broker log entries in this window.</p>}</div> : null}
        </> : loading}
      </Section>
      <Section title="Internal metrics" ruled={false}>
        {internal ? <><dl className="mt-3 grid gap-3 sm:grid-cols-2"><WidgetFact label="Endpoint" value={internal.endpoint} /><WidgetFact label="Format" value={internal.format} /></dl><h5 className="mt-4 text-xs font-semibold text-enamel-soft">Counters</h5><div className="mt-2"><ClientPager pager={counterPager} noun={counterNoun} searchLabel="Filter counters" /></div><ul className="mt-2 divide-y divide-track border-y border-track">{counterPager.rows.map(({ item: [name, value] }) => <li key={name} className="flex justify-between gap-3 py-2 text-sm"><span className="break-all font-mono text-enamel">{name}</span><span className="font-mono tabular-nums text-enamel-bright">{value}</span></li>)}</ul>{Object.keys(internal.counters).length === 0 ? <p className={`mt-2 ${bodyText}`}>No counters reported.</p> : null}<p className={`mt-3 ${fieldHint}`}>{internal.note}</p></> : loading}
      </Section>
    </div>
    <Section title="Broker-published $SYS metrics">
      {sys ? sys.available ? <><p className={`mt-1 ${fieldHint}`}>{sys.note}</p><div className="mt-3"><ClientPager pager={sysPager} noun={sysMetricNoun} searchLabel="Filter $SYS metrics" /></div><ul className="mt-3 divide-y divide-track border-y border-track">{sysPager.rows.map(({ item: [topic, metric] }) => <li key={topic} className="grid gap-2 py-2 sm:grid-cols-3"><span className="break-all font-mono text-sm text-enamel">{topic}</span><span className="font-mono text-sm tabular-nums text-enamel-bright">{metric.value}</span><time dateTime={metric.observed_at} className="font-mono text-xs tabular-nums text-enamel-muted">{new Date(metric.observed_at).toLocaleString()}</time></li>)}</ul>{Object.keys(sys.metrics).length === 0 ? <p className={`mt-3 ${bodyText}`}>No $SYS metrics observed yet.</p> : null}</> : <p className="mt-3 text-sm text-lamp">Unavailable: {sys.reason || 'No reason provided.'}</p> : loading}
    </Section>
    <Section title="Diagnostic checks"><div className="mt-3 grid gap-x-8 gap-y-4 sm:grid-cols-3 sm:divide-x sm:divide-track">{(['tcp','tls','mqtt'] as const).map((name) => { const check = data?.diagnostics?.[name]; return <div key={name} className="sm:px-6 sm:first:pl-0 sm:last:pr-0"><div className="flex items-center justify-between gap-2"><strong className="font-mono text-sm uppercase text-enamel-bright">{name}</strong><SeverityStatusBadge status={check?.status ?? 'not run'} /></div>
      {check ? <DiagnosticCheckDetail name={name} check={check} /> : <p className={`mt-2 ${fieldHint}`}>Check not run.</p>}
    </div> })}</div></Section>
  </section>
}

type DiagnosticCheck = NonNullable<NonNullable<DiagnosticsPayload['diagnostics']>[keyof NonNullable<DiagnosticsPayload['diagnostics']>]>
// Reachable is not verified: enamel when up, unlit when disabled or not run, amber otherwise.
function SeverityStatusBadge({ status }: { status: string }) {
  const tone: LampTone = status === 'connected' || status === 'reachable' ? 'neutral' : status === 'disabled' || status === 'not run' ? 'off' : 'caution'
  return <Lamp tone={tone}>{status}</Lamp>
}
function DiagnosticCheckDetail({ name, check }: { name: 'tcp' | 'tls' | 'mqtt'; check: DiagnosticCheck }) {
  const facts = name === 'tcp' && 'latency_ms' in check ? [['Latency', `${check.latency_ms} ms`], ['Address', check.address]] : name === 'tls' && 'version' in check ? [['TLS version', check.version || 'n/a'], ['Cipher', check.cipher || 'n/a']] : name === 'mqtt' && 'client_id' in check ? [['Client ID', check.client_id || 'n/a'], ['Subscriptions', check.subscriptions.join(', ') || 'None']] : []
  return <><dl className="mt-2 space-y-2">{facts.map(([label, value]) => <Fact key={label} label={label} value={<span className="break-all">{value}</span>} />)}</dl><p className={`mt-2 ${fieldHint}`}>{check.error || 'No error reported.'}</p></>
}
