import type { SparkplugDecodedPayload, SparkplugMetadata } from '../broker/useBrokerStream'
import { ClientPager } from '../lists/ClientPager'
import { useClientPage } from '../lists/useClientPage'
import { Fact, Plate } from '../ui/primitives'
import { fieldHint, tableHead, tableRow } from '../ui/styles'

const sparkplugMetricNoun = { one: 'Sparkplug metric', many: 'Sparkplug metrics' }

export function SparkplugBadge({ metadata }: { metadata: SparkplugMetadata }) {
  return <Plate>Sparkplug {metadata.message_type}</Plate>
}

export function SparkplugDetails({
  metadata,
  sparkplugMetrics,
  compact = false,
}: {
  metadata: SparkplugMetadata
  sparkplugMetrics?: SparkplugDecodedPayload
  compact?: boolean
}) {
  const items = [
    ['Group', metadata.group_id],
    ['Message', metadata.message_type],
    ['Edge node', metadata.edge_node_id],
    ['Device', metadata.device_id],
  ].filter(([, value]) => Boolean(value))
  // The broker caps decoded metrics per payload (default 50, configurable), so they can outgrow a page.
  const pager = useClientPage(sparkplugMetrics?.metrics ?? [], { pageSize: 25 })

  return (
    <div className={`${compact ? 'mt-3' : 'mt-4'} border-t border-track pt-3`}>
      <div className="flex flex-wrap items-center gap-2">
        <SparkplugBadge metadata={metadata} />
        <Plate>{metadata.namespace}</Plate>
      </div>
      <dl className="mt-3 grid gap-3 sm:grid-cols-2">
        {items.map(([label, value]) => (
          <Fact key={label} label={label} value={<span className="break-all">{value}</span>} />
        ))}
      </dl>
      {sparkplugMetrics && sparkplugMetrics.metrics.length > 0 ? (
        <div className="mt-3">
          <p className="text-xs font-semibold text-enamel-soft">
            Decoded metrics
            {sparkplugMetrics.truncated ? ` (showing ${sparkplugMetrics.metrics.length} of more)` : ` (${sparkplugMetrics.metrics.length})`}
          </p>
          <div className="mt-2"><ClientPager pager={pager} noun={sparkplugMetricNoun} /></div>
          <div className="mt-2 table-scroll">
            <table className="w-full text-xs">
              <thead>
                <tr className="border-b border-track-strong">
                  <th className={`${tableHead} text-left`}>Name</th>
                  <th className={`${tableHead} text-left`}>Type</th>
                  <th className={`${tableHead} text-left`}>Value</th>
                </tr>
              </thead>
              <tbody>
                {pager.rows.map(({ item: metric, index }) => (
                  <tr key={`${metric.name}-${index}`} className={tableRow}>
                    <td className="break-all py-2 pr-4 font-mono text-enamel-bright">{metric.name || <span className="italic text-enamel-muted">{metric.alias ? `alias ${metric.alias}` : 'unnamed'}</span>}</td>
                    <td className="py-2 pr-4 font-mono text-enamel-soft">{metric.datatype}</td>
                    <td className="break-all py-2 pr-4 font-mono text-enamel">
                      {metric.is_null ? (
                        <span className="italic text-enamel-muted">null</span>
                      ) : (
                        String(metric.value ?? '')
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {sparkplugMetrics.truncated ? (
            <p className={`mt-1.5 ${fieldHint}`}>
              Showing {sparkplugMetrics.metrics.length} metric{sparkplugMetrics.metrics.length !== 1 ? 's' : ''}. More were received but omitted to stay within the configured limit.
            </p>
          ) : null}
        </div>
      ) : null}
    </div>
  )
}
