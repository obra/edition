import { useEffect, useMemo, useRef, useState } from 'react'
import type { ChangeEvent, KeyboardEvent } from 'react'
import type { SidebarFeed, SidebarTopic } from '../api/types'

export interface QuickSwitcherProps {
  open: boolean
  topics: SidebarTopic[]
  feeds: SidebarFeed[]
  onClose: () => void
  onSelectTopic: (topic: SidebarTopic) => void
  onSelectFeed: (feed: SidebarFeed) => void
}

type SwitcherEntry =
  | { kind: 'topic'; topic: SidebarTopic }
  | { kind: 'feed'; feed: SidebarFeed }

interface Ranked<T> {
  value: T
  score: number
}

/**
 * Case-insensitive subsequence match. Returns null when the query does not
 * match, otherwise a rank: 0 for prefix matches, then 1 + index of the first
 * matched character so earlier matches sort first.
 */
function fuzzyScore(text: string, query: string): number | null {
  if (query.length === 0) {
    return 0
  }
  const haystack = text.toLowerCase()
  const needle = query.toLowerCase()
  if (haystack.startsWith(needle)) {
    return 0
  }

  let needleIndex = 0
  let firstMatch = -1
  for (let index = 0; index < haystack.length && needleIndex < needle.length; index += 1) {
    if (haystack[index] === needle[needleIndex]) {
      if (needleIndex === 0) {
        firstMatch = index
      }
      needleIndex += 1
    }
  }
  if (needleIndex < needle.length) {
    return null
  }
  return 1 + firstMatch
}

function rankBy<T>(values: T[], query: string, label: (value: T) => string): Ranked<T>[] {
  const ranked: Ranked<T>[] = []
  for (const value of values) {
    const score = fuzzyScore(label(value), query)
    if (score !== null) {
      ranked.push({ value, score })
    }
  }
  ranked.sort((a, b) => a.score - b.score)
  return ranked
}

export function QuickSwitcher({
  open,
  topics,
  feeds,
  onClose,
  onSelectTopic,
  onSelectFeed,
}: QuickSwitcherProps) {
  const [query, setQuery] = useState('')
  const [activeIndex, setActiveIndex] = useState(0)
  const inputRef = useRef<HTMLInputElement>(null)

  useEffect(() => {
    if (!open) {
      return
    }
    setQuery('')
    setActiveIndex(0)
    inputRef.current?.focus()
  }, [open])

  const rankedTopics = useMemo(() => rankBy(topics, query, (topic) => topic.name), [topics, query])
  const rankedFeeds = useMemo(() => rankBy(feeds, query, (feed) => feed.title), [feeds, query])

  const entries = useMemo<SwitcherEntry[]>(
    () => [
      ...rankedTopics.map(({ value }): SwitcherEntry => ({ kind: 'topic', topic: value })),
      ...rankedFeeds.map(({ value }): SwitcherEntry => ({ kind: 'feed', feed: value })),
    ],
    [rankedTopics, rankedFeeds],
  )

  const clampedActiveIndex = entries.length === 0 ? -1 : Math.min(activeIndex, entries.length - 1)
  const activeEntry = clampedActiveIndex === -1 ? undefined : entries[clampedActiveIndex]

  const selectEntry = (entry: SwitcherEntry) => {
    if (entry.kind === 'topic') {
      onSelectTopic(entry.topic)
    } else {
      onSelectFeed(entry.feed)
    }
  }

  const handleQueryChange = (event: ChangeEvent<HTMLInputElement>) => {
    setQuery(event.target.value)
    setActiveIndex(0)
  }

  const handleKeyDown = (event: KeyboardEvent<HTMLInputElement>) => {
    if (event.key === 'ArrowDown') {
      event.preventDefault()
      if (entries.length === 0) {
        return
      }
      setActiveIndex((current) => (Math.min(current, entries.length - 1) + 1) % entries.length)
      return
    }
    if (event.key === 'ArrowUp') {
      event.preventDefault()
      if (entries.length === 0) {
        return
      }
      setActiveIndex(
        (current) => (Math.min(current, entries.length - 1) - 1 + entries.length) % entries.length,
      )
      return
    }
    if (event.key === 'Enter') {
      event.preventDefault()
      if (activeEntry !== undefined) {
        selectEntry(activeEntry)
      }
      return
    }
    if (event.key === 'Escape') {
      event.preventDefault()
      onClose()
    }
  }

  if (!open) {
    return null
  }

  const optionClasses = (isActive: boolean) =>
    `block w-full cursor-pointer rounded-md px-3 py-2 text-left text-sm transition-colors duration-150 ${
      isActive ? 'bg-cobalt-fill text-white' : 'text-prose hover:bg-surface-hover hover:text-ink'
    }`

  return (
    <div
      className="fixed inset-0 z-50 flex items-start justify-center bg-ink/35 dark:bg-black/60 safe-modal-top-offset backdrop-blur-[2px]"
      onClick={(event) => {
        if (event.target === event.currentTarget) onClose()
      }}
    >
      <div
        role="dialog"
        aria-modal="true"
        aria-label="Quick switcher"
        className="w-full max-w-md overflow-hidden rounded-xl border border-border bg-canvas shadow-2xl"
      >
        <input
          ref={inputRef}
          type="search"
          aria-label="Search topics and feeds"
          placeholder="Jump to a topic or feed..."
          value={query}
          onChange={handleQueryChange}
          onKeyDown={handleKeyDown}
          className="w-full border-b border-border bg-canvas px-4 py-3 text-sm text-ink placeholder:text-subtle outline-none"
        />
        <div role="listbox" aria-label="Topics and feeds" className="max-h-80 overflow-y-auto p-2">
          {entries.length === 0 ? (
            <p className="px-3 py-3 text-[13px] text-muted">No matches</p>
          ) : (
            <>
              {rankedTopics.length > 0 ? (
                <div className="px-3 pb-1 pt-2 text-[13px] font-medium text-subtle">
                  Topics
                </div>
              ) : null}
              {rankedTopics.map(({ value }, index) => {
                const isActive = index === clampedActiveIndex
                return (
                  <button
                    key={`topic-${value.id}`}
                    type="button"
                    role="option"
                    aria-selected={isActive}
                    data-active={isActive ? 'true' : 'false'}
                    onClick={() => onSelectTopic(value)}
                    className={optionClasses(isActive)}
                  >
                    {value.name}
                  </button>
                )
              })}
              {rankedFeeds.length > 0 ? (
                <div className="px-3 pb-1 pt-2.5 text-[13px] font-medium text-subtle">
                  Feeds
                </div>
              ) : null}
              {rankedFeeds.map(({ value }, feedIndex) => {
                const index = rankedTopics.length + feedIndex
                const isActive = index === clampedActiveIndex
                return (
                  <button
                    key={`feed-${value.id}`}
                    type="button"
                    role="option"
                    aria-selected={isActive}
                    data-active={isActive ? 'true' : 'false'}
                    onClick={() => onSelectFeed(value)}
                    className={optionClasses(isActive)}
                  >
                    {value.title}
                  </button>
                )
              })}
            </>
          )}
        </div>
      </div>
    </div>
  )
}
