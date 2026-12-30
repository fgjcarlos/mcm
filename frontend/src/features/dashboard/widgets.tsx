import type { BrokerTrafficItem } from '../broker/useBrokerStream'
import { Fact, Section } from '../ui/primitives'
import { bodyText, fieldHint } from '../ui/styles'

// A fact of a widget; place it inside a <dl>.
export function WidgetFact({ label, value }: { label: string; value: string }) {
  return <Fact label={label} value={value} />
}

export function HotspotCard({ title, empty, items, level = 3, ruled, className }: { title: string; empty: string; items: BrokerTrafficItem[]; level?: 3 | 4; ruled?: boolean; className?: string }) {
  return (
    <Section title={title} level={level} ruled={ruled} className={className}>
      {items.length === 0 ? <p className={`mt-3 ${bodyText}`}>{empty}</p> : <TrafficBars items={items} />}
    </Section>
  )
}

// Share bars: an enamel fill on a raised track, square ends (circles belong to lamps).
export function TrafficBars({ items }: { items: BrokerTrafficItem[] }) {
  const maxCount = Math.max(...items.map((item) => item.count), 1)

  return (
    <div className="mt-3 space-y-4">
      {items.map((item) => (
        <div key={item.name}>
          <div className="flex items-center justify-between gap-3 text-sm">
            <span className="break-all font-mono text-enamel-bright">{item.name}</span>
            <span className="font-mono tabular-nums text-enamel">{item.count}</span>
          </div>
          <div className="mt-2 h-1.5 bg-frame-high">
            <div className="h-full bg-enamel" style={{ width: `${Math.max(6, (item.count / maxCount) * 100)}%` }} />
          </div>
          <p className={`mt-1 ${fieldHint}`}>{item.percentage.toFixed(0)}% of recent messages</p>
        </div>
      ))}
    </div>
  )
}
