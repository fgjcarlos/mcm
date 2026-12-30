import { defaultClientNote, type BrokerRatePoint, type BrokerTrafficMetrics, type TopicMessage } from '../broker/useBrokerStream'
import { SparkplugDetails } from '../live-feed/SparkplugDetails'
import { Section } from '../ui/primitives'
import { bodyText, fieldHint, notice } from '../ui/styles'
import { HotspotCard, TrafficBars, WidgetFact } from './widgets'

// Recent traffic on the dashboard home: hairline sections, columns divided by track hairlines.
const trafficColumn = 'lg:border-t-0 lg:px-8 lg:pt-0 lg:first:pl-0 lg:last:pr-0'

export function DashboardPanel({ metrics, topics, latestTopic }: { metrics: BrokerTrafficMetrics; topics: TopicMessage[]; latestTopic?: TopicMessage }) {
  const hasRateSamples = metrics.rate_points.some((point) => point.count > 0)

  return (
    // The detail below the home summary (#359): one heading, its parts one level down.
    <Section title="Recent traffic" ruled={false} className="mt-10 border-t border-track-strong pt-8">
      <div className="mt-6 grid gap-y-6 lg:grid-cols-3 lg:divide-x lg:divide-track">
        <Section level={4} title="Message rate" className={trafficColumn}>
          <p className="mt-3 flex items-baseline gap-2">
            <span className="font-mono text-3xl font-semibold tabular-nums text-enamel-bright">{metrics.message_rate_per_minute.toFixed(1)}</span>
            <span className="font-mono text-sm text-enamel-soft">msg/min</span>
          </p>
          <p className={`mt-1 ${bodyText}`}>{metrics.message_count} messages in the last {Math.round(metrics.window_seconds / 60)} minutes.</p>
          <RateChart points={metrics.rate_points} />
          {!hasRateSamples ? <p className={`mt-3 ${fieldHint}`}>Waiting for the first rate sample</p> : null}
        </Section>

        <HotspotCard title="Top topics" empty="No topic activity in the recent window." items={metrics.top_topics} level={4} className={trafficColumn} />

        <Section level={4} title="Top clients" className={trafficColumn}>
          {metrics.top_clients_available && metrics.top_clients.length > 0 ? (
            <TrafficBars items={metrics.top_clients} />
          ) : (
            <div className={`mt-3 space-y-3 ${notice.neutral}`}>
              <p className="font-semibold text-enamel">Client IDs unavailable</p>
              <p>{metrics.top_clients_note || defaultClientNote}</p>
              <dl className="grid gap-3 sm:grid-cols-2">
                <WidgetFact label="Observed messages" value={String(metrics.message_count)} />
                <WidgetFact label="Topic hotspots" value={String(metrics.top_topics.length)} />
              </dl>
            </div>
          )}
        </Section>
      </div>

      <div className="mt-8 grid gap-y-6 border-t border-track pt-6 lg:grid-cols-[0.85fr_1.15fr] lg:divide-x lg:divide-track">
        <Section level={4} title="Metric source" className={trafficColumn}>
          <dl className="mt-3 grid gap-3 sm:grid-cols-3">
            <WidgetFact label="Source" value={metrics.persistence || 'Browser memory'} />
            <WidgetFact label="Window" value={`${Math.round(metrics.window_seconds / 60)} min`} />
            <WidgetFact label="Samples" value={String(metrics.rate_points.length)} />
          </dl>
        </Section>
        <Section level={4} title="Latest activity" className={trafficColumn}>
          {latestTopic ? (
            <div className="mt-3">
              <div className="flex flex-col gap-2 sm:flex-row sm:items-start sm:justify-between">
                <p className="break-all font-mono text-sm text-enamel-bright">{latestTopic.topic}</p>
                <span className="shrink-0 font-mono text-xs tabular-nums text-enamel-muted">{new Date(latestTopic.observed_at).toLocaleTimeString()}</span>
              </div>
              <p className="mt-2 line-clamp-2 break-all font-mono text-xs text-enamel">{latestTopic.payload_preview || 'Payload preview unavailable.'}</p>
              <dl className="mt-3 grid gap-3 sm:grid-cols-3">
                <WidgetFact label="Format" value={latestTopic.payload_format ?? 'unknown'} />
                <WidgetFact label="Bytes" value={String(latestTopic.payload_bytes ?? 0)} />
                <WidgetFact label="Recent list" value={`${topics.length} messages`} />
              </dl>
              {latestTopic.sparkplug ? <SparkplugDetails metadata={latestTopic.sparkplug} sparkplugMetrics={latestTopic.sparkplug_metrics} compact /> : null}
            </div>
          ) : (
            <p className={`mt-3 ${bodyText}`}>Waiting for topic traffic from the broker stream.</p>
          )}
        </Section>
      </div>
    </Section>
  )
}

function RateChart({ points }: { points: BrokerRatePoint[] }) {
  const visiblePoints = points.slice(-8)
  const maxCount = Math.max(...visiblePoints.map((point) => point.count), 1)

  return (
    <div className="mt-4 flex h-24 items-end gap-1.5 border-b border-track-strong pb-1" aria-label="Recent message rate chart">
      {visiblePoints.length === 0 ? (
        <span className={`self-center ${bodyText}`}>No rate samples yet.</span>
      ) : (
        visiblePoints.map((point) => {
          const label = `${point.count} messages at ${new Date(point.timestamp).toLocaleTimeString([], { minute: '2-digit', second: '2-digit' })}`
          return (
            <div key={point.timestamp} className="flex h-full min-w-0 flex-1 flex-col items-center gap-1">
              {/* A flex-1 well gives the bar's percentage height a definite base. */}
              <div className="flex w-full flex-1 items-end">
                <div className="w-full bg-enamel-soft" style={{ height: `${Math.max(8, (point.count / maxCount) * 100)}%` }} title={label} aria-label={label} />
              </div>
              <span className="font-mono text-[0.625rem] tabular-nums text-enamel-muted">{new Date(point.timestamp).toLocaleTimeString([], { minute: '2-digit', second: '2-digit' })}</span>
            </div>
          )
        })
      )}
    </div>
  )
}
