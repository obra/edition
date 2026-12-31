// Techmeme-style story lines under each Front Page topic: source, headline,
// "More:" outlets and "Bluesky:" voices. Every link opens in a new tab.
import { useState } from 'react'
import type { JSX, ReactNode } from 'react'
import type { FrontPageSource, FrontPageStory } from '../api/types'
import { safeExternalUrl } from '../lib/url'

/** Text placed before item `index` of `count` in "a, b, and c" style. */
function andSeparator(index: number, count: number): string {
  if (index === 0) return ''
  if (count === 2) return ' and '
  return index === count - 1 ? ', and ' : ', '
}

/** "a", "a and b", "a, b, and c". */
export function joinWithAnd(items: string[]): string {
  return items.map((item, i) => andSeparator(i, items.length) + item).join('')
}

function ExternalLink({
  url,
  className,
  children,
}: {
  url: string
  className?: string
  children: ReactNode
}): JSX.Element {
  const href = safeExternalUrl(url)
  if (!href) return <span className={className}>{children}</span>
  return (
    <a
      href={href}
      target="_blank"
      rel="noopener noreferrer"
      className={className}
    >
      {children}
    </a>
  )
}

const lineClass = 'mt-1 text-[12.5px] leading-[1.55] text-prose'
const nameLinkClass =
  'text-cobalt hover:underline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-cobalt'
const toggleClass =
  'cursor-pointer font-semibold text-muted hover:text-ink hover:underline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-cobalt'

/** Lists longer than MORE_LIMIT show MORE_SHOWN names and a "+N more" toggle. */
const MORE_LIMIT = 8
const MORE_SHOWN = 6

function MoreLine({ sources }: { sources: FrontPageSource[] }): JSX.Element {
  const [expanded, setExpanded] = useState(false)
  const capped = sources.length > MORE_LIMIT
  const visible = capped && !expanded ? sources.slice(0, MORE_SHOWN) : sources
  return (
    <div data-testid="front-page-story-more" className={lineClass}>
      <span className="font-bold text-muted">More:</span>{' '}
      {visible.map((source, index) => (
        <span key={`${source.name}-${index}`}>
          {index > 0 ? ', ' : null}
          <ExternalLink url={source.url} className={nameLinkClass}>
            {source.name}
          </ExternalLink>
        </span>
      ))}
      {capped ? (
        <>
          {', '}
          <button
            type="button"
            aria-expanded={expanded}
            onClick={() => setExpanded((open) => !open)}
            className={toggleClass}
          >
            {expanded ? 'less' : `+${sources.length - MORE_SHOWN} more`}
          </button>
        </>
      ) : null}
    </div>
  )
}

function StoryLine({
  story,
  lead,
}: {
  story: FrontPageStory
  lead: boolean
}): JSX.Element {
  const image = lead ? safeExternalUrl(story.image_url) : null
  const summary = lead ? story.summary?.trim() : ''
  return (
    <div
      data-testid="front-page-story"
      className="border-b border-border-subtle py-3.5 last:border-b-0"
    >
      <div className="flex items-start gap-3.5">
        <div className="min-w-0 flex-1">
          <div className="text-[12.5px] font-semibold text-muted">
            {story.source}:
          </div>
          <ExternalLink
            url={story.url}
            className={`font-serif font-bold leading-[1.3] text-ink hover:underline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-cobalt ${
              lead ? 'text-[21px]' : 'text-[16px]'
            }`}
          >
            {story.headline}
          </ExternalLink>
          {summary ? (
            <span className="text-[13.5px] leading-[1.5] text-muted">
              {' '}
              — {summary}
            </span>
          ) : null}
        </div>
        {image ? (
          <img
            src={image}
            alt=""
            loading="lazy"
            className="hidden h-[76px] w-[110px] shrink-0 rounded object-cover sm:block"
          />
        ) : null}
      </div>

      {story.more_sources.length > 0 ? (
        <MoreLine sources={story.more_sources} />
      ) : null}

      {story.bluesky.length > 0 ? (
        <div data-testid="front-page-story-bluesky" className={lineClass}>
          <span className="font-bold text-[#0a7aff]">Bluesky:</span>{' '}
          {story.bluesky.map((voice, index) => (
            <span key={voice.handle}>
              {andSeparator(index, story.bluesky.length)}
              <ExternalLink url={voice.url} className={nameLinkClass}>
                @{voice.handle}
              </ExternalLink>
            </span>
          ))}
        </div>
      ) : null}
    </div>
  )
}

export function FrontPageStoryList({
  stories,
}: {
  stories: FrontPageStory[]
}): JSX.Element | null {
  if (stories.length === 0) return null
  return (
    <div data-testid="front-page-stories" className="mt-3">
      {stories.map((story, index) => (
        <StoryLine
          key={`${story.kind}-${story.id}`}
          story={story}
          lead={index === 0}
        />
      ))}
    </div>
  )
}
