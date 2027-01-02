import { useMemo, useState } from 'react'
import type { JSX } from 'react'
import type {
  Edition,
  EditionSummary,
  EditionTopicBrief,
  SidebarData,
  SidebarTopic,
} from '../api/types'
import { formatAge } from '../lib/format'
import { sanitizeHtml } from '../lib/sanitizeHtml'
import { safeExternalUrl } from '../lib/url'
import { FrontPageStoryList } from './FrontPageStoryList'
import {
  IconChevron,
  IconNewspaper,
  IconRefresh,
} from './Icons'

export interface FrontPageProps {
  edition: Edition | null
  editionList: EditionSummary[]
  selectedEditionId: number | null
  editionLoading?: boolean
  generating: boolean
  aiEnabled: boolean
  sidebar: SidebarData | null
  isOffline?: boolean
  onSelectTopic: (topicId: number) => void
  onSelectAllUnread: () => void
  onRefreshEdition: () => void
  onSelectEdition: (id: number | null) => void
  onMarkTopicRead: (topicId: number) => void
  /** Unused since the local Front Page redesign (topic feedback lives in the sidebar); kept so App.tsx is unchanged. */
  onTopicFeedback: (topicId: number, value: -1 | 0 | 1) => void
}

const EDITION_DATE = new Intl.DateTimeFormat('en-US', {
  weekday: 'long',
  month: 'short',
  day: 'numeric',
})

/** Local-time masthead label, independent of the UTC title stored on the server. */
export function editionPeriodLabel(periodEnd: string): string {
  const date = new Date(periodEnd)
  if (Number.isNaN(date.getTime())) return 'Edition'
  const hour = date.getHours()
  const bucket =
    hour >= 5 && hour < 12
      ? 'Morning'
      : hour >= 12 && hour < 17
        ? 'Afternoon'
        : hour >= 17 && hour < 22
          ? 'Evening'
          : 'Overnight'
  return `${EDITION_DATE.format(date)} · ${bucket} Edition`
}

function updatedLabel(periodEnd: string): string {
  const age = formatAge(periodEnd)
  if (!age) return ''
  return age === 'now' ? 'Updated just now' : `Updated ${age} ago`
}

/**
 * Rendered edition HTML is sanitized with the shared defence-in-depth helper,
 * then every surviving http(s) anchor is forced to open safely in a new tab.
 */
export function sanitizeEditionHtml(html: string): string {
  const sanitized = sanitizeHtml(html)
  if (!sanitized) return ''
  const parsed = new DOMParser().parseFromString(sanitized, 'text/html')
  for (const anchor of Array.from(parsed.body.querySelectorAll('a'))) {
    const href = anchor.getAttribute('href') ?? ''
    if (safeExternalUrl(href)) {
      anchor.setAttribute('target', '_blank')
      anchor.setAttribute('rel', 'noopener noreferrer')
    }
  }
  return parsed.body.innerHTML
}

function unreadLabel(unread: number): string {
  return unread > 0 ? `${unread} unread` : 'Caught up'
}

function liveUnread(
  brief: EditionTopicBrief,
  sidebar: SidebarData | null,
): number {
  if (brief.topic_id == null) return brief.unread_count
  const topic = sidebar?.topics.find((entry) => entry.id === brief.topic_id)
  return topic ? topic.unread_count : brief.unread_count
}

function byBriefOrder(a: EditionTopicBrief, b: EditionTopicBrief): number {
  return a.sort_order - b.sort_order || a.topic_name.localeCompare(b.topic_name)
}

function isActiveSidebarTopic(topic: SidebarTopic): boolean {
  return !topic.is_dimmed && topic.feedback_value !== -1
}

function bySidebarOrder(a: SidebarTopic, b: SidebarTopic): number {
  const aActive = isActiveSidebarTopic(a)
  const bActive = isActiveSidebarTopic(b)
  if (aActive !== bActive) return aActive ? -1 : 1
  return (
    b.sort_score - a.sort_score ||
    b.unread_count - a.unread_count ||
    a.name.localeCompare(b.name)
  )
}

const primaryButtonClass =
  'inline-flex min-h-[44px] items-center gap-1.5 rounded-full border border-cobalt/25 bg-cobalt-soft px-4 text-[14px] font-medium text-cobalt transition-colors duration-150 hover:bg-cobalt-soft/70 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-cobalt sm:min-h-[32px] sm:px-3.5 sm:text-[13px]'

const footerLinkClass =
  'inline-flex min-h-[44px] items-center gap-1 font-medium text-cobalt hover:underline disabled:cursor-default disabled:no-underline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-cobalt sm:min-h-[28px]'

function TopicBriefCard({
  brief,
  unread,
  onSelectTopic,
  onMarkTopicRead,
}: {
  brief: EditionTopicBrief
  unread: number
  onSelectTopic: (topicId: number) => void
  onMarkTopicRead: (topicId: number) => void
}): JSX.Element {
  const topicId = brief.topic_id
  const openTopic = (): void => {
    if (topicId != null) onSelectTopic(topicId)
  }
  const summaryHtml = brief.summary_html.trim()
  const storyLabel = `${brief.story_count} ${brief.story_count === 1 ? 'story' : 'stories'}`
  return (
    <article
      data-testid="front-page-topic-card"
      data-topic-id={topicId ?? undefined}
      className="pb-2 pt-7"
    >
      <button
        type="button"
        onClick={openTopic}
        disabled={topicId == null}
        className="flex min-h-[44px] w-full min-w-0 items-center gap-2 border-b border-border pb-1.5 text-left focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-cobalt disabled:cursor-default sm:min-h-[32px]"
      >
        {brief.topic_source === 'manual' ? (
          <span
            aria-hidden="true"
            title="Custom topic"
            className="h-1.5 w-1.5 shrink-0 rounded-full bg-cobalt"
          />
        ) : null}
        <span className="min-w-0 flex-1 truncate text-[11px] font-bold uppercase tracking-[0.09em] text-cobalt">
          {brief.topic_name}
        </span>
        <span className="shrink-0 text-[12px] font-semibold tabular-nums text-subtle">
          <span>{storyLabel}</span>
          <span aria-hidden="true"> · </span>
          <span>{unreadLabel(unread)}</span>
        </span>
      </button>

      {summaryHtml ? (
        <div
          className="edition-prose mt-3 max-w-none text-[15px] leading-[1.55]"
          dangerouslySetInnerHTML={{
            __html: sanitizeEditionHtml(summaryHtml),
          }}
        />
      ) : null}

      <FrontPageStoryList stories={brief.stories ?? []} />

      <div className="mt-2 flex flex-wrap items-center gap-x-2 text-[13px]">
        <button
          type="button"
          onClick={openTopic}
          disabled={topicId == null}
          className={footerLinkClass}
        >
          All {storyLabel} <span aria-hidden="true">→</span>
        </button>
        {topicId != null && unread > 0 ? (
          <>
            <span aria-hidden="true" className="text-subtle">
              ·
            </span>
            <button
              type="button"
              onClick={() => onMarkTopicRead(topicId)}
              className={`${footerLinkClass} text-muted`}
            >
              Mark topic read
            </button>
          </>
        ) : null}
      </div>
    </article>
  )
}

function TopicDirectory({
  topics,
  onSelectTopic,
}: {
  topics: SidebarTopic[]
  onSelectTopic: (topicId: number) => void
}): JSX.Element {
  return (
    <ul
      data-testid="front-page-topic-directory"
      className="divide-y divide-border"
    >
      {topics.map((topic) => {
        const active = isActiveSidebarTopic(topic)
        return (
          <li
            key={topic.id}
            data-topic-id={topic.id}
            className={`py-4 ${active ? '' : 'opacity-60'}`}
          >
            <button
              type="button"
              onClick={() => onSelectTopic(topic.id)}
              className="flex min-h-[44px] w-full min-w-0 items-center gap-2.5 text-left focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-cobalt"
            >
              {topic.source === 'manual' ? (
                <span
                  aria-hidden="true"
                  title="Custom topic"
                  className="h-1.5 w-1.5 shrink-0 rounded-full bg-cobalt"
                />
              ) : null}
              <span className="min-w-0 flex-1 font-serif text-[20px] font-medium leading-[1.25] text-ink">
                {topic.name}
              </span>
              <span className="shrink-0 rounded-full bg-surface px-2 py-0.5 text-[12px] font-medium tabular-nums text-muted">
                {unreadLabel(topic.unread_count)}
              </span>
              <IconChevron className="h-3.5 w-3.5 shrink-0 text-subtle" />
            </button>
            {topic.description ? (
              <p className="mt-1 pl-0.5 text-[14px] leading-[1.55] text-muted">
                {topic.description}
              </p>
            ) : null}
          </li>
        )
      })}
    </ul>
  )
}

function BuildingFirstEdition({
  topics,
  onSelectAllUnread,
  onSelectTopic,
}: {
  topics: SidebarTopic[]
  onSelectAllUnread: () => void
  onSelectTopic: (topicId: number) => void
}): JSX.Element {
  return (
    <section className="rounded-xl border border-border bg-surface/60 px-5 py-6">
      <h2 className="font-serif text-[22px] font-medium leading-[1.25] text-ink">
        Building your first Edition...
      </h2>
      <p className="mt-2 max-w-[60ch] text-[14px] leading-[1.6] text-muted">
        Edition is reading your feeds and drafting today's briefing. You can
        jump straight into the stream while it finishes.
      </p>
      <button
        type="button"
        onClick={onSelectAllUnread}
        className={`mt-4 ${primaryButtonClass}`}
      >
        Open All Unread
      </button>
      {topics.length > 0 ? (
        <ul className="mt-5 border-t border-border pt-2">
          {topics.map((topic) => (
            <li key={topic.id}>
              <button
                type="button"
                onClick={() => onSelectTopic(topic.id)}
                className="flex min-h-[44px] w-full min-w-0 items-center gap-2 py-2 text-left text-[14px] text-prose transition-colors duration-150 hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-cobalt"
              >
                <span className="min-w-0 flex-1 truncate">{topic.name}</span>
                <span className="shrink-0 text-[13px] tabular-nums text-muted">
                  {unreadLabel(topic.unread_count)}
                </span>
                <IconChevron className="h-3 w-3 shrink-0 text-subtle" />
              </button>
            </li>
          ))}
        </ul>
      ) : null}
    </section>
  )
}

export function FrontPage({
  edition,
  editionList,
  selectedEditionId,
  editionLoading = false,
  generating,
  aiEnabled,
  sidebar,
  isOffline = false,
  onSelectTopic,
  onSelectAllUnread,
  onRefreshEdition,
  onSelectEdition,
  onMarkTopicRead,
}: FrontPageProps): JSX.Element {
  const [mutedOpen, setMutedOpen] = useState(false)

  const { activeBriefs, mutedBriefs } = useMemo(() => {
    const briefs = [...(edition?.topic_briefs ?? [])].sort(byBriefOrder)
    return {
      activeBriefs: briefs.filter((brief) => !brief.is_dimmed),
      mutedBriefs: briefs.filter((brief) => brief.is_dimmed),
    }
  }, [edition])

  const directoryTopics = useMemo(
    () => [...(sidebar?.topics ?? [])].sort(bySidebarOrder),
    [sidebar],
  )
  const buildingTopics = useMemo(
    () => directoryTopics.filter(isActiveSidebarTopic),
    [directoryTopics],
  )
  const showEditionPicker = editionList.length > 1
  const pickerValue =
    selectedEditionId != null ? String(selectedEditionId) : 'latest'
  const updated = edition ? updatedLabel(edition.period_end) : ''
  const blurbHtml = edition ? sanitizeEditionHtml(edition.summary_html) : ''
  const refreshDisabled = generating || isOffline || !aiEnabled

  return (
    <div data-testid="front-page" className="safe-px-stream">
      <div className="mx-auto max-w-[780px] pb-16 pt-4 md:pt-6">
        <header className="border-b border-border pb-5">
          <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1 text-[12px] font-medium uppercase tracking-[0.09em] text-subtle">
            <IconNewspaper className="h-4 w-4 text-cobalt" />
            <span>Front Page</span>
            {updated ? (
              <span className="ml-auto normal-case tracking-normal">
                {updated}
              </span>
            ) : null}
          </div>
          <div className="mt-2 flex flex-wrap items-end justify-between gap-x-4 gap-y-3">
            <h1 className="min-w-0 font-serif text-[26px] font-medium leading-[1.12] tracking-[-0.025em] text-ink sm:text-[30px]">
              {edition ? editionPeriodLabel(edition.period_end) : 'Front Page'}
            </h1>
            <div className="flex flex-wrap items-center gap-2">
              {showEditionPicker ? (
                <label className="flex items-center gap-1.5 text-[13px] text-muted">
                  <span className="sr-only">Past editions</span>
                  <select
                    aria-label="Past editions"
                    value={pickerValue}
                    onChange={(event) => {
                      const value = event.target.value
                      onSelectEdition(value === 'latest' ? null : Number(value))
                    }}
                    className="min-h-[44px] rounded-lg border border-border bg-canvas px-2.5 text-base text-ink focus:border-cobalt focus:outline-none sm:min-h-[34px]"
                  >
                    <option value="latest">Latest</option>
                    {editionList.map((entry) => (
                      <option key={entry.id} value={String(entry.id)}>
                        {editionPeriodLabel(entry.period_end)}
                      </option>
                    ))}
                  </select>
                </label>
              ) : null}
              {aiEnabled ? (
                <button
                  type="button"
                  disabled={refreshDisabled}
                  onClick={onRefreshEdition}
                  className="inline-flex min-h-[44px] items-center gap-1.5 rounded-lg border border-border bg-canvas px-3 text-[13px] font-medium text-prose transition-colors duration-150 hover:bg-surface-hover hover:text-ink disabled:cursor-not-allowed disabled:opacity-50 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-cobalt sm:min-h-[34px]"
                >
                  <IconRefresh
                    className={`h-3.5 w-3.5 ${
                      generating ? 'animate-spin text-cobalt' : ''
                    }`}
                  />
                  Refresh
                </button>
              ) : null}
            </div>
          </div>
          {generating ? (
            <p role="status" className="mt-2.5 text-[13px] text-cobalt">
              Building a fresh Edition...
            </p>
          ) : null}
          {editionLoading ? (
            <p role="status" className="mt-2.5 text-[13px] text-subtle">
              Loading edition...
            </p>
          ) : null}
        </header>

        {!edition ? (
          <div className="mt-6">
            {aiEnabled ? (
              <BuildingFirstEdition
                topics={buildingTopics}
                onSelectAllUnread={onSelectAllUnread}
                onSelectTopic={onSelectTopic}
              />
            ) : directoryTopics.length > 0 ? (
              <section aria-label="Topic directory" className="mt-4">
                <h2 className="mb-1 font-serif text-[22px] font-medium text-ink">
                  Topics
                </h2>
                <p className="mb-3 text-[14px] text-muted">
                  Choose a topic to read its latest stories.
                </p>
                <TopicDirectory
                  topics={directoryTopics}
                  onSelectTopic={onSelectTopic}
                />
              </section>
            ) : (
              <p className="text-[14px] text-muted">
                No topics yet. Add feeds and Edition will start clustering them.
              </p>
            )}
          </div>
        ) : (
          <>
            {blurbHtml ? (
              <section
                data-testid="front-page-blurb"
                className="border-b border-border py-6"
              >
                <div
                  className="edition-prose max-w-none text-[17px] leading-[1.64] text-prose sm:text-[18px]"
                  dangerouslySetInnerHTML={{ __html: blurbHtml }}
                />
              </section>
            ) : null}

            <div>
              {activeBriefs.map((brief) => (
                <TopicBriefCard
                  key={brief.id}
                  brief={brief}
                  unread={liveUnread(brief, sidebar)}
                  onSelectTopic={onSelectTopic}
                  onMarkTopicRead={onMarkTopicRead}
                />
              ))}
            </div>

            {mutedBriefs.length > 0 ? (
              <section className="mt-4 border-t border-border pt-4">
                <button
                  type="button"
                  aria-expanded={mutedOpen}
                  onClick={() => setMutedOpen((open) => !open)}
                  className="flex min-h-[44px] w-full items-center gap-1.5 rounded-md py-1 text-[13px] font-medium text-muted transition-colors duration-150 hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-cobalt sm:min-h-[32px]"
                >
                  <IconChevron open={mutedOpen} className="h-3.5 w-3.5 text-subtle" />
                  <span>{`Muted topics (${mutedBriefs.length})`}</span>
                </button>
                {mutedOpen ? (
                  <div className="mt-2">
                    {mutedBriefs.map((brief) => {
                      const topicId = brief.topic_id
                      const unread = liveUnread(brief, sidebar)
                      return (
                        <div
                          key={brief.id}
                          data-testid="front-page-muted-topic"
                          className="flex min-w-0 items-center gap-2 rounded-lg px-1 py-2 opacity-70"
                        >
                          <button
                            type="button"
                            onClick={() => {
                              if (topicId != null) onSelectTopic(topicId)
                            }}
                            disabled={topicId == null}
                            className="min-h-[44px] min-w-0 flex-1 truncate text-left text-[14px] text-prose transition-colors duration-150 hover:text-ink disabled:cursor-default focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-cobalt sm:min-h-0"
                          >
                            {brief.topic_name}
                          </button>
                          <span className="shrink-0 text-[13px] tabular-nums text-muted">
                            {unreadLabel(unread)}
                          </span>
                        </div>
                      )
                    })}
                  </div>
                ) : null}
              </section>
            ) : null}

            {activeBriefs.length === 0 && mutedBriefs.length === 0 ? (
              <p className="py-6 text-[14px] text-muted">
                This edition has no topic briefs yet.
              </p>
            ) : null}
          </>
        )}
      </div>
    </div>
  )
}
