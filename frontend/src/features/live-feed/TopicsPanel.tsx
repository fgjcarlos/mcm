import { useState } from 'react'
import { liveTopicWindow, type BrokerStreamState, type LiveTopicMessage, type SchemaValidation, type TopicMessage } from '../broker/useBrokerStream'
import { ClientPager } from '../lists/ClientPager'
import { useClientPage } from '../lists/useClientPage'
import { Lamp, Plate } from '../ui/primitives'
import { bodyText, codeBlock, fieldHint, fieldLabel, input, notice, textLink } from '../ui/styles'
import { emptyFeedText } from './feedText'
import { LiveFeedChrome } from './LiveFeedChrome'
import { SparkplugBadge, SparkplugDetails } from './SparkplugDetails'
import { isTopicFilterActive, isTopicPatternValid, matchesTopicFilter } from './topicFilter'
import { useLiveFeed } from './useLiveFeed'

const messageNoun = { one: 'message', many: 'messages' }

// Live Topics view (issue #357): compact rows on the left, the detail of the
// selected message on the right (the newest visible one until a row is
// chosen), a topic filter, a visual pause and the limit of the live window.
export function TopicsPanel({ topics, streamState }: { topics: LiveTopicMessage[]; streamState: BrokerStreamState }) {
  const feed = useLiveFeed(topics, liveTopicWindow)
  const [filterText, setFilterText] = useState('')
  const [selectedId, setSelectedId] = useState<number | null>(null)

  const shown = feed.visible.filter((topic) => matchesTopicFilter(topic.topic, filterText))
  const pager = useClientPage(shown)
  const selected = selectedId === null ? undefined : shown.find((topic) => topic.id === selectedId)
  const detail = selected ?? shown[0]
  let fallbackNotice = ''
  if (selectedId !== null && !selected && detail) {
    fallbackNotice = feed.visible.some((topic) => topic.id === selectedId)
      ? 'The selected message is hidden by the filter; showing the newest match.'
      : 'The selected message left the live window; showing the newest message.'
  }
  const invalidPattern = isTopicFilterActive(filterText) && !isTopicPatternValid(filterText)

  return (
    <section className="mt-8">
      <LiveFeedChrome feed={feed} streamState={streamState} windowSize={liveTopicWindow} noun={messageNoun} label="Topic feed" />

      <div className="mt-6 flex flex-wrap items-end gap-4 border-t border-track pt-4">
        <label className="flex flex-col gap-2"><span className={fieldLabel}>Filter topics</span>
          <input type="search" aria-label="Filter topics" aria-describedby="topic-filter-help" value={filterText} onChange={(event) => setFilterText(event.target.value)} className={`${input} w-72 max-w-full font-mono`} />
        </label>
        {isTopicFilterActive(filterText) ? <button type="button" onClick={() => setFilterText('')} className={`h-9 text-sm ${textLink}`}>Clear filter</button> : null}
        <p id="topic-filter-help" className={`w-full max-w-[68ch] ${fieldHint}`}>Text matches part of a topic, ignoring case. With + (one level) or # (the remaining levels, last only) it matches as an MQTT topic filter, such as factory/+/temperature.</p>
        {invalidPattern ? <p className="w-full text-sm text-lamp">Not a valid MQTT topic filter: + and # must fill a whole level, and # must be the last level.</p> : null}
      </div>

      <div className="mt-6 grid gap-x-8 gap-y-6 lg:grid-cols-2">
        <section aria-label="Topic messages" className="min-w-0">
          {shown.length > 0 ? (
            <div className="space-y-4">
              <ClientPager pager={pager} noun={messageNoun} />
              <ol className="divide-y divide-track border-y border-track">
                {pager.rows.map(({ item: topic }) => <TopicRow key={topic.id} topic={topic} chosen={topic.id === selected?.id} inDetail={topic.id === detail?.id} onSelect={() => setSelectedId(topic.id)} />)}
              </ol>
            </div>
          ) : (
            <p className={bodyText}>{emptyFeedText({
              noun: messageNoun,
              filterLabel: 'filter',
              receivedAny: feed.visible.length > 0,
              pausedWhileArriving: feed.mode === 'paused' && feed.arrivedWhilePaused > 0,
              streamState,
            })}</p>
          )}
        </section>

        <section aria-label="Message detail" className="min-w-0 border-t border-track pt-4 lg:border-l lg:border-t-0 lg:pl-8 lg:pt-0">
          <h3 className="text-sm font-semibold text-enamel-soft">{selected ? 'Selected message' : 'Newest message'}</h3>
          {fallbackNotice ? <p className="mt-3 text-sm text-lamp">{fallbackNotice}</p> : null}
          {detail ? (
            <>
              <p className="mt-2 break-all font-mono text-xl font-semibold text-enamel-bright">{detail.topic}</p>
              <p className="mt-1 font-mono text-xs text-enamel-muted">Received {detail.observed_at} ({new Date(detail.observed_at).toLocaleString()})</p>
              {detail.schema_validation ? <SchemaValidationDetails validation={detail.schema_validation} /> : null}
              {detail.sparkplug ? <SparkplugDetails key={detail.id} metadata={detail.sparkplug} sparkplugMetrics={detail.sparkplug_metrics} /> : null}
              <PayloadMetadata event={detail} />
              <pre className={`mt-4 max-h-64 ${codeBlock}`}>{detail.payload_preview}</pre>
            </>
          ) : (
            <p className={`mt-3 ${bodyText}`}>Choose a message to see its payload here.</p>
          )}
        </section>
      </div>
    </section>
  )
}

// chosen: the row the user picked, exposed as pressed. inDetail: the row whose
// message the detail shows, which is the newest one until a row is chosen; it
// is only highlighted, since the user did not press it.
function TopicRow({ topic, chosen, inDetail, onSelect }: { topic: LiveTopicMessage; chosen: boolean; inDetail: boolean; onSelect: () => void }) {
  return (
    <li>
      <button type="button" aria-pressed={chosen} onClick={onSelect} className={`block w-full px-2 py-2 text-left transition-colors duration-150 hover:bg-frame-raised ${inDetail ? 'bg-frame-high' : ''}`}>
        <span className="flex flex-wrap items-center gap-2">
          {/* The row in the detail is lit like the current nav item; the lamp sits inside the topic so a long topic never wraps away from it. */}
          <span className="min-w-0 break-all font-mono text-sm text-enamel-bright"><span aria-hidden="true" className={`mr-2 inline-block size-1.5 rounded-full align-middle ${inDetail ? 'bg-enamel-bright' : ''}`} />{topic.topic}</span>
          {topic.schema_validation ? <SchemaValidationBadge validation={topic.schema_validation} /> : null}
          {topic.sparkplug ? <SparkplugBadge metadata={topic.sparkplug} /> : null}
          <time dateTime={topic.observed_at} className="ml-auto shrink-0 font-mono text-xs tabular-nums text-enamel-muted">{new Date(topic.observed_at).toLocaleTimeString()}</time>
        </span>
        <span className="mt-1 block truncate font-mono text-xs text-enamel-soft">{topic.payload_preview || 'Payload preview unavailable.'}</span>
        <PayloadSummary event={topic} />
      </button>
    </li>
  )
}

// A schema result is a check, not an activation: valid stays enamel, invalid is a caution.
function SchemaValidationBadge({ validation }: { validation: SchemaValidation }) {
  return <Lamp tone={validation.valid ? 'neutral' : 'caution'}>Schema {validation.valid ? 'valid' : 'invalid'}</Lamp>
}

function SchemaValidationDetails({ validation }: { validation: SchemaValidation }) {
  return (
    <div className={`mt-4 ${validation.valid ? 'border-t border-track pt-3' : notice.caution}`}>
      <div className="flex flex-wrap items-center gap-2">
        <SchemaValidationBadge validation={validation} />
        <Plate>{validation.schema_name}</Plate>
        <Plate>{validation.topic_filter}</Plate>
      </div>
      {!validation.valid && validation.errors?.length ? (
        <ul className="mt-3 list-disc space-y-1 pl-5 font-mono text-xs text-enamel">
          {validation.errors.map((error) => (
            <li key={error} className="break-all">{error}</li>
          ))}
        </ul>
      ) : null}
    </div>
  )
}

function PayloadMetadata({ event }: { event: TopicMessage }) {
  const inspection = event.payload_inspection
  const chips = payloadChips(event)

  return (
    <div className="mt-4 space-y-3 border-t border-track pt-3">
      <div className="flex flex-wrap gap-2">
        {chips.map((chip) => (
          <Plate key={chip}>{chip}</Plate>
        ))}
      </div>
      {inspection?.json_valid ? (
        <div className="grid gap-3 text-sm text-enamel sm:grid-cols-2">
          {inspection.detected_type === 'json_object' ? (
            <div className="sm:col-span-2">
              <p className={fieldHint}>Top-level keys</p>
              <div className="mt-2 flex flex-wrap gap-2">
                {(inspection.json_top_level_keys ?? []).length === 0 ? (
                  <span className="text-enamel-soft">No keys.</span>
                ) : (
                  inspection.json_top_level_keys?.map((key) => (
                    <Plate key={key}>{key}</Plate>
                  ))
                )}
              </div>
            </div>
          ) : null}
          {inspection.detected_type === 'json_array' ? <PayloadFact label="Elements" value={String(inspection.json_element_count ?? 0)} /> : null}
          {inspection.detected_type === 'json_scalar' && inspection.json_scalar_summary ? <PayloadFact label="Scalar" value={inspection.json_scalar_summary} /> : null}
        </div>
      ) : (
        <p className={bodyText}>Preview remains bounded and escaped by the UI; raw payloads are not persisted.</p>
      )}
    </div>
  )
}

function PayloadSummary({ event }: { event: TopicMessage }) {
  // A span so it can sit inside a row button.
  return (
    <span className="mt-1 flex flex-wrap gap-x-3 gap-y-1">
      {payloadChips(event).map((chip) => (
        <span key={chip} className="font-mono text-[0.6875rem] text-enamel-muted">{chip}</span>
      ))}
    </span>
  )
}

function PayloadFact({ label, value }: { label: string; value: string }) {
  return (
    <div>
      <p className={fieldHint}>{label}</p>
      <p className="mt-1 break-all font-mono text-enamel-bright">{value}</p>
    </div>
  )
}

function payloadChips(event: TopicMessage) {
  const inspection = event.payload_inspection
  const type = inspection?.detected_type ?? event.payload_format ?? 'unknown'
  const bytes = inspection?.byte_length ?? event.payload_bytes
  return [
    type,
    bytes === undefined ? undefined : `${bytes} bytes`,
    inspection?.json_valid ? 'valid JSON' : event.payload_format === 'json' ? 'JSON' : undefined,
    event.schema_validation ? `schema ${event.schema_validation.valid ? 'valid' : 'invalid'}` : undefined,
    (inspection?.truncated ?? event.truncated) ? 'truncated' : undefined,
  ].filter((chip): chip is string => Boolean(chip))
}
