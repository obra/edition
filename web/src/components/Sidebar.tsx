import { useMemo, useState } from 'react'
import type {
  Category,
  SidebarData,
  SidebarFeed,
  SidebarTopic,
  StreamScope,
  SyncMeta,
} from '../api/types'
import { formatAge } from '../lib/format'
import {
  IconChevron,
  IconCloudOff,
  IconMinus,
  IconNewspaper,
  IconPlus,
  IconRefresh,
  IconSearch,
} from './Icons'
import { ThemeToggle } from './ThemeToggle'

export interface SidebarProps {
  sidebar: SidebarData | null
  activeScope: StreamScope
  scopeId: number | null
  mobileOpen?: boolean
  onCloseMobile?: () => void
  onSelectScope: (scope: StreamScope, scopeId?: number | null) => void
  onTopicFeedback: (topicId: number, value: -1 | 0 | 1) => void
  onAddFeed: () => void
  onManageTopics?: () => void
  syncMeta?: SyncMeta | null
  syncing?: boolean
  isOffline?: boolean
  pendingSyncCount?: number
  onSyncNow?: () => void
}

function isActiveTopic(topic: SidebarTopic): boolean {
  return topic.feedback_value !== -1 && !topic.is_dimmed
}

function bySortScore(a: SidebarTopic, b: SidebarTopic): number {
  return (
    b.sort_score - a.sort_score ||
    b.unread_count - a.unread_count ||
    a.name.localeCompare(b.name)
  )
}

function feedCategoryName(feed: SidebarFeed, categories: Category[]): string {
  return (
    feed.category_name ??
    categories.find((category) => category.id === feed.category_id)?.name ??
    'Uncategorized'
  )
}

interface FeedGroup {
  name: string
  feeds: SidebarFeed[]
}

function groupFeeds(feeds: SidebarFeed[], categories: Category[]): FeedGroup[] {
  const byCategory = new Map<string, SidebarFeed[]>()
  for (const feed of feeds) {
    const name = feedCategoryName(feed, categories)
    const group = byCategory.get(name) ?? []
    group.push(feed)
    byCategory.set(name, group)
  }

  return [...byCategory.entries()]
    .map(([name, groupedFeeds]) => ({
      name,
      feeds: groupedFeeds.sort((a, b) => a.title.localeCompare(b.title)),
    }))
    .sort((a, b) => {
      const aUncat = a.name.toLowerCase() === 'uncategorized'
      const bUncat = b.name.toLowerCase() === 'uncategorized'
      if (aUncat !== bUncat) return aUncat ? 1 : -1
      return a.name.localeCompare(b.name)
    })
}

const rowBase =
  'flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left text-sm transition-colors duration-150 focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt'
const rowSelected =
  'bg-canvas font-medium text-ink shadow-[0_1px_2px_rgba(17,19,24,0.06)] ring-1 ring-border/80 dark:bg-raised'
const rowIdle = 'text-prose hover:bg-surface-hover hover:text-ink'

const feedbackBase =
  'flex h-6 w-6 items-center justify-center rounded-md transition-colors duration-150 focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt'
const feedbackIdle = 'text-subtle hover:bg-surface-hover hover:text-ink'

export function Sidebar({
  sidebar,
  activeScope,
  scopeId,
  mobileOpen = false,
  onCloseMobile,
  onSelectScope,
  onTopicFeedback,
  onAddFeed,
  onManageTopics,
  syncMeta = null,
  syncing = false,
  isOffline = false,
  pendingSyncCount = 0,
  onSyncNow,
}: SidebarProps) {
  const [feedsOpen, setFeedsOpen] = useState(false)
  const [feedQuery, setFeedQuery] = useState('')

  const { activeTopics, mutedTopics } = useMemo(() => {
    const topics = sidebar?.topics ?? []
    return {
      activeTopics: topics.filter(isActiveTopic).sort(bySortScore),
      mutedTopics: topics
        .filter((topic) => !isActiveTopic(topic))
        .sort((a, b) => a.name.localeCompare(b.name)),
    }
  }, [sidebar])

  const feedGroups = useMemo(() => {
    const query = feedQuery.trim().toLowerCase()
    const feeds = (sidebar?.feeds ?? []).filter((feed) =>
      feed.title.toLowerCase().includes(query),
    )
    return groupFeeds(feeds, sidebar?.categories ?? [])
  }, [sidebar, feedQuery])

  function isSelected(scope: StreamScope, id?: number): boolean {
    if (activeScope !== scope) return false
    if (scope === 'frontpage' || scope === 'all' || scope === 'saved') return true
    return scopeId === id
  }

  return (
    <>
      {mobileOpen ? (
        <button
          type="button"
          aria-label="Close sidebar"
          className="fixed inset-0 z-30 bg-ink/30 dark:bg-black/50 backdrop-blur-[1px] md:hidden"
          onClick={onCloseMobile}
        />
      ) : null}
      <aside
        data-testid="sidebar"
        className={`fixed inset-y-0 left-0 z-40 flex h-full w-60 shrink-0 flex-col border-r border-border bg-surface pt-[var(--safe-top)] pb-[var(--safe-bottom)] pl-[var(--safe-left)] text-prose transition-transform duration-200 md:sticky md:top-0 md:h-[100dvh] md:translate-x-0 md:transition-none ${
          mobileOpen ? 'translate-x-0' : '-translate-x-full md:translate-x-0'
        }`}
      >
        <div className="flex h-14 shrink-0 items-center px-4">
          <span className="font-serif text-[22px] font-semibold leading-none tracking-[-0.03em] text-ink">
            Edition
          </span>
        </div>

        <div className="flex-1 overflow-y-auto px-2.5 pb-4">
          <nav aria-label="Scopes" className="space-y-0.5">
            <button
              type="button"
              data-testid="scope-frontpage"
              aria-current={isSelected('frontpage') ? 'page' : undefined}
              onClick={() => onSelectScope('frontpage')}
              className={`${rowBase} ${isSelected('frontpage') ? rowSelected : rowIdle}`}
            >
              <IconNewspaper className="h-3.5 w-3.5 shrink-0 text-subtle" />
              <span className="min-w-0 flex-1 truncate">Front Page</span>
            </button>
            <button
              type="button"
              data-testid="scope-all"
              aria-current={isSelected('all') ? 'page' : undefined}
              onClick={() => onSelectScope('all')}
              className={`${rowBase} ${isSelected('all') ? rowSelected : rowIdle}`}
            >
              <span className="min-w-0 flex-1 truncate">All Unread</span>{' '}
              <span className="shrink-0 text-[13px] tabular-nums text-muted">
                {sidebar?.all_unread ?? 0}
              </span>
            </button>
            <button
              type="button"
              data-testid="scope-saved"
              aria-current={isSelected('saved') ? 'page' : undefined}
              onClick={() => onSelectScope('saved')}
              className={`${rowBase} ${isSelected('saved') ? rowSelected : rowIdle}`}
            >
              <span className="min-w-0 flex-1 truncate">Saved</span>{' '}
              <span className="shrink-0 text-[13px] tabular-nums text-muted">
                {sidebar?.saved_count ?? 0}
              </span>
            </button>
          </nav>

          <section className="mt-6">
            <div className="flex items-center justify-between px-2.5 pb-1.5">
              <h2 className="text-[13px] font-medium text-muted">Topics</h2>
              {onManageTopics ? (
                <button
                  type="button"
                  aria-label="Manage topics"
                  onClick={onManageTopics}
                  className="rounded px-1.5 py-0.5 text-[13px] font-medium text-subtle transition-colors duration-150 hover:bg-surface-hover hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt"
                >
                  + New topic
                </button>
              ) : null}
            </div>
            <div className="space-y-0.5">
              {[...activeTopics, ...mutedTopics].map((topic) => {
                const selected = isSelected('topic', topic.id)
                const muted = !isActiveTopic(topic)
                return (
                  <div
                    key={topic.id}
                    data-testid="topic-row"
                    data-topic-id={topic.id}
                    className={`group flex min-w-0 items-center gap-0.5 rounded-lg pr-0.5 ${
                      muted ? 'opacity-50' : ''
                    }`}
                  >
                    <button
                      type="button"
                      aria-current={selected ? 'page' : undefined}
                      onClick={() => onSelectScope('topic', topic.id)}
                      className={`${rowBase} min-w-0 flex-1 ${selected ? rowSelected : rowIdle}`}
                    >
                      {topic.source === 'manual' ? (
                        <span
                          aria-hidden="true"
                          title="Custom topic"
                          className="h-1.5 w-1.5 shrink-0 rounded-full bg-cobalt"
                        />
                      ) : null}
                      <span className="min-w-0 flex-1 truncate">{topic.name}</span>{' '}
                      <span className="shrink-0 text-[13px] tabular-nums text-muted">
                        {topic.unread_count}
                      </span>
                    </button>
                    <div
                      className={`shrink-0 items-center ${
                        topic.feedback_value !== 0
                          ? 'flex'
                          : 'hidden group-hover:flex group-focus-within:flex'
                      }`}
                    >
                      <button
                        type="button"
                        aria-label={`Into ${topic.name}`}
                        aria-pressed={topic.feedback_value === 1}
                        onClick={(event) => {
                          event.stopPropagation()
                          onTopicFeedback(topic.id, topic.feedback_value === 1 ? 0 : 1)
                        }}
                        className={`${feedbackBase} ${
                          topic.feedback_value === 1
                            ? 'bg-cobalt-soft text-cobalt'
                            : feedbackIdle
                        }`}
                      >
                        <IconPlus className="h-3 w-3" />
                      </button>
                      <button
                        type="button"
                        aria-label={`Not into ${topic.name}`}
                        aria-pressed={topic.feedback_value === -1}
                        onClick={(event) => {
                          event.stopPropagation()
                          onTopicFeedback(topic.id, topic.feedback_value === -1 ? 0 : -1)
                        }}
                        className={`${feedbackBase} ${
                          topic.feedback_value === -1
                            ? 'bg-red-50 dark:bg-crimson/12 text-crimson'
                            : feedbackIdle
                        }`}
                      >
                        <IconMinus className="h-3 w-3" />
                      </button>
                    </div>
                  </div>
                )
              })}
            </div>
          </section>

          <section className="mt-6 border-t border-border pt-4">
            <h2>
              <button
                type="button"
                aria-expanded={feedsOpen}
                onClick={() => setFeedsOpen((open) => !open)}
                className="flex w-full items-center justify-between rounded-md px-2.5 py-1 text-[13px] font-medium text-muted transition-colors duration-150 hover:text-ink"
              >
                <span>Feeds</span>
                <IconChevron open={feedsOpen} className="h-3.5 w-3.5 text-subtle" />
              </button>
            </h2>
            {feedsOpen ? (
              <div className="mt-2">
                <div className="relative px-1 pb-2.5">
                  <IconSearch className="pointer-events-none absolute left-3 top-[13px] h-3.5 w-3.5 -translate-y-1/2 text-subtle" />
                  <input
                    type="search"
                    aria-label="Search feeds"
                    placeholder="Search feeds"
                    value={feedQuery}
                    onChange={(event) => setFeedQuery(event.target.value)}
                    className="w-full rounded-lg border border-border bg-canvas py-1.5 pl-7 pr-2.5 text-[13px] text-ink placeholder:text-subtle focus:border-cobalt focus:outline-none"
                  />
                </div>
                {feedGroups.length === 0 ? (
                  <p className="px-2.5 py-2 text-[13px] text-muted">No feeds match.</p>
                ) : (
                  feedGroups.map((group) => (
                    <div key={group.name} className="mb-3">
                      <h3 className="px-2.5 pb-1 text-[13px] font-medium text-subtle">
                        {group.name}
                      </h3>
                      {group.feeds.map((feed) => (
                        <button
                          key={feed.id}
                          type="button"
                          data-testid={`feed-row-${feed.id}`}
                          aria-current={isSelected('feed', feed.id) ? 'page' : undefined}
                          onClick={() => onSelectScope('feed', feed.id)}
                          className={`${rowBase} ${isSelected('feed', feed.id) ? rowSelected : rowIdle}`}
                        >
                          {feed.error_count > 0 ? (
                            <span
                              role="img"
                              title={feed.last_error || 'Feed error'}
                              aria-label={`Error: ${feed.last_error || 'feed error'}`}
                              className="h-2 w-2 shrink-0 rounded-full bg-crimson"
                            />
                          ) : null}
                          <span
                            className={`min-w-0 flex-1 truncate ${
                              feed.paused ? 'text-subtle' : ''
                            }`}
                          >
                            {feed.title}
                          </span>
                          {feed.paused ? (
                            <span className="shrink-0 text-[13px] italic text-subtle">
                              Paused
                            </span>
                          ) : null}
                          <span className="shrink-0 text-[13px] tabular-nums text-muted">
                            {feed.unread_count}
                          </span>
                        </button>
                      ))}
                    </div>
                  ))
                )}
              </div>
            ) : null}
          </section>
        </div>

        <div className="space-y-2 border-t border-border p-3">
          {onSyncNow ? (
            <div
              data-testid="sidebar-sync-status"
              className="flex items-center justify-between gap-2 px-1 text-[12px] text-muted"
            >
              <span className="inline-flex min-w-0 items-center gap-1.5">
                {isOffline ? (
                  <IconCloudOff className="h-3.5 w-3.5 shrink-0 text-subtle" />
                ) : (
                  <span
                    aria-hidden="true"
                    className={`h-1.5 w-1.5 shrink-0 rounded-full ${
                      syncing
                        ? 'animate-pulse bg-cobalt'
                        : pendingSyncCount > 0
                          ? 'bg-amber-500'
                          : syncMeta?.lastSyncedAt
                            ? 'bg-emerald-500'
                            : 'bg-subtle'
                    }`}
                  />
                )}
                <span className="truncate tabular-nums">
                  {syncing
                    ? 'Syncing...'
                    : isOffline
                      ? pendingSyncCount > 0
                        ? `Offline · ${pendingSyncCount} waiting`
                        : syncMeta && syncMeta.articleCount > 0
                          ? `Offline · ${syncMeta.articleCount} stories`
                          : 'Offline'
                      : pendingSyncCount > 0
                        ? `${pendingSyncCount} waiting to sync`
                        : syncMeta?.lastSyncedAt
                          ? (() => {
                              const age = formatAge(syncMeta.lastSyncedAt)
                              const when = age === 'now' ? 'just now' : `${age} ago`
                              return `${syncMeta.articleCount} offline · ${when}`
                            })()
                          : 'Syncing offline library...'}
                </span>
              </span>
              <button
                type="button"
                aria-label="Sync offline library"
                disabled={syncing || isOffline}
                onClick={onSyncNow}
                className="flex h-6 w-6 shrink-0 items-center justify-center rounded-md text-subtle transition-colors duration-150 hover:bg-surface-hover hover:text-ink disabled:cursor-not-allowed disabled:opacity-40 focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt"
              >
                <IconRefresh
                  className={`h-3.5 w-3.5 ${syncing ? 'animate-spin text-cobalt' : ''}`}
                />
              </button>
            </div>
          ) : null}
          <ThemeToggle />
          <button
            type="button"
            onClick={onAddFeed}
            className="flex w-full items-center justify-center rounded-lg border border-border bg-canvas px-3 py-2 text-[13px] font-medium text-prose shadow-[0_1px_2px_rgba(17,19,24,0.04)] transition-colors duration-150 hover:bg-surface-hover dark:bg-raised dark:hover:bg-border hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt"
          >
            Manage feeds
          </button>
        </div>
      </aside>
    </>
  )
}
