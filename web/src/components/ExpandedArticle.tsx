import { useEffect, useRef, useState, type JSX } from 'react'
import { ImageViewer } from './ImageViewer'
import type { Article, StoryVoicesSummary } from '../api/types'
import { sanitizeHtml } from '../lib/sanitizeHtml'
import { safeExternalUrl } from '../lib/url'
import { StoryContextPanel } from './StoryContextPanel'

export interface ExpandedArticleProps {
  article: Article
  onToggleRead: (isRead: boolean) => void
  onToggleSave: (isSaved: boolean) => void
  onFeedback: (value: 1 | -1) => void
  onRefetch?: (articleId: number) => Promise<void> | void
  onUpdateNote?: (articleId: number, note: string) => Promise<void> | void
  onDeleteSaved?: (articleId: number) => Promise<void> | void
  /**
   * Cluster source tabs disable this: the cluster card above the tabs owns
   * Into/Not-into, so voting here would target the wrong reader unit.
   */
  showFeedback?: boolean
  /**
   * Embedded inside StoryCard or SubArticleRow, which already render the
   * article title and feed name; omits duplicate heading/feed chrome and
   * nested card padding so the prose sits flush inside its parent.
   */
  embedded?: boolean
  voices?: StoryVoicesSummary
  defaultSourcesCollapsed?: boolean
  onLoadAllVoices?: (kind: 'cluster' | 'article', id: number, refresh?: boolean) => Promise<StoryVoicesSummary>
  onMuteSocialAccount?: (accountId: number) => Promise<boolean | void> | boolean | void
  onUnmuteSocialAccount?: (accountId: number) => Promise<boolean | void> | boolean | void
}

const actionButtonClass =
  'rounded-md border border-border bg-canvas px-2.5 py-1 text-[13px] font-medium text-prose transition-colors duration-150 hover:bg-surface-hover hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt'

const noteLinkClass =
  'text-[13px] font-medium text-cobalt underline decoration-cobalt/35 underline-offset-2 transition-colors duration-150 hover:text-cobalt-hover'

function formatAbsoluteTimestamp(publishedAt: string): string {
  const date = new Date(publishedAt)
  if (Number.isNaN(date.getTime())) return publishedAt

  return date.toLocaleString('en-US', {
    month: 'short',
    day: 'numeric',
    year: 'numeric',
    hour: 'numeric',
    minute: '2-digit',
  })
}

function errorMessage(error: unknown, fallback: string): string {
  return error instanceof Error && error.message ? error.message : fallback
}

export function ExpandedArticle({
  article,
  onToggleRead,
  onToggleSave,
  onFeedback,
  onRefetch,
  onUpdateNote,
  onDeleteSaved,
  showFeedback = true,
  embedded = false,
  voices,
  defaultSourcesCollapsed = false,
  onLoadAllVoices,
  onMuteSocialAccount,
  onUnmuteSocialAccount,
}: ExpandedArticleProps): JSX.Element {
  const [showExtracted, setShowExtracted] = useState(true)
  const [busy, setBusy] = useState<'' | 'refetch' | 'note' | 'delete'>('')
  const [refetchError, setRefetchError] = useState('')
  const [actionError, setActionError] = useState('')
  const [noteEditing, setNoteEditing] = useState(false)
  const [noteDraft, setNoteDraft] = useState(article.note ?? '')
  const [confirmDelete, setConfirmDelete] = useState(false)
  const [viewerImage, setViewerImage] = useState<HTMLImageElement | null>(null)
  const proseRef = useRef<HTMLDivElement>(null)

  useEffect(() => {
    setNoteDraft(article.note ?? '')
    setNoteEditing(false)
    setRefetchError('')
    setActionError('')
  }, [article.id, article.note])

  const canShowExtracted =
    article.extraction_status === 'ok' &&
    Boolean(article.extracted_html?.trim())
  const hasFeedContent = Boolean(article.content_html?.trim())
  const showingExtracted =
    canShowExtracted && (showExtracted || !hasFeedContent)
  const html = sanitizeHtml(
    showingExtracted
      ? (article.extracted_html ?? '')
      : (article.content_html ?? ''),
  )
  const hasContent = html.trim().length > 0
  useEffect(() => {
    proseRef.current?.querySelectorAll('img').forEach((img) => {
      img.tabIndex = 0
      img.setAttribute('role', 'button')
      img.setAttribute('aria-label', img.alt || 'Open image')
    })
  }, [html])
  const externalUrl = safeExternalUrl(article.url)
  const cleanAuthor = article.author
    ? article.author
        .replace(/^;+|;+$/g, '')
        .replace(/;+/g, ', ')
        .trim()
    : ''
  const extractionIssue =
    article.is_saved &&
    (article.extraction_status === 'failed' ||
      article.extraction_status === 'skipped')
  const extractionMessage =
    article.extraction_error?.trim() ||
    (article.extraction_status === 'skipped'
      ? 'This page could not be extracted into Reader view.'
      : 'Could not fetch a readable copy of this page.')
  const hasNote = Boolean(article.note?.trim())

  const run = (
    kind: 'refetch' | 'note' | 'delete',
    action: () => Promise<void> | void,
    fallback: string,
    onDone?: () => void,
  ): Promise<void> => {
    if (busy) return Promise.resolve()
    setBusy(kind)
    setRefetchError('')
    setActionError('')
    return Promise.resolve()
      .then(action)
      .then(onDone)
      .catch((error) => {
        const setError = kind === 'refetch' ? setRefetchError : setActionError
        setError(errorMessage(error, fallback))
      })
      .finally(() => setBusy(''))
  }
  const refetch = (): Promise<void> => run('refetch', () => onRefetch?.(article.id), 'Could not refetch this page.')
  const saveNote = (note: string): Promise<void> =>
    run('note', () => onUpdateNote?.(article.id, note), 'Could not save your note.', () => setNoteEditing(false))
  const deleteBookmark = (): Promise<void> =>
    run('delete', () => onDeleteSaved?.(article.id), 'Could not delete this bookmark.')
      .finally(() => setConfirmDelete(false))
  const startNote = (): void => {
    setNoteDraft(article.note ?? '')
    setActionError('')
    setNoteEditing(true)
  }

  return (
    <div
      role="region"
      aria-label={article.title}
      className={embedded ? 'mt-3' : 'bg-canvas px-6 py-5'}
    >
      <article className="max-w-[65ch]">
        {!embedded && (
          <h2 className="font-serif text-xl font-medium tracking-[-0.02em] text-ink">
            {article.title}
          </h2>
        )}
        <div
          className={`${
            embedded ? '' : 'mt-1.5'
          } flex flex-wrap items-center gap-x-2 gap-y-1 text-[13px] text-subtle`}
        >
          {!embedded && (
            <>
              <span className="font-medium text-muted">
                {article.feed_title}
              </span>
              <span aria-hidden="true">·</span>
            </>
          )}
          {cleanAuthor && (
            <>
              <span>{cleanAuthor}</span>
              <span aria-hidden="true">·</span>
            </>
          )}
          <time dateTime={article.published_at} className="tabular-nums">
            {formatAbsoluteTimestamp(article.published_at)}
          </time>
          {externalUrl && (
            <>
              <span aria-hidden="true">·</span>
              <a
                href={externalUrl}
                target="_blank"
                rel="noopener noreferrer"
                className="underline decoration-border underline-offset-2 transition-colors duration-150 hover:text-ink"
              >
                Open original
              </a>
            </>
          )}
          {canShowExtracted && hasFeedContent && (
            <>
              <span aria-hidden="true">·</span>
              <button
                type="button"
                aria-pressed={showingExtracted}
                onClick={() => setShowExtracted((current) => !current)}
                className="font-medium text-cobalt underline decoration-cobalt/35 underline-offset-2 transition-colors duration-150 hover:text-cobalt-hover focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt"
              >
                {showingExtracted ? 'Feed view' : 'Reader view'}
              </button>
            </>
          )}
        </div>

        {extractionIssue ? (
          <div role="status" data-testid="extraction-status-banner" className="mt-4 rounded-lg border border-border bg-surface px-4 py-3 text-[13px] text-prose">
            <p>{extractionMessage}</p>
            <div className="mt-2 flex flex-wrap items-center gap-3">
              {externalUrl ? (
                <a href={externalUrl} target="_blank" rel="noopener noreferrer" className="font-medium text-cobalt underline decoration-cobalt/35 underline-offset-2 transition-colors duration-150 hover:text-cobalt-hover">Open original</a>
              ) : null}
              {onRefetch ? (
                <button type="button" disabled={busy === 'refetch'} onClick={() => void refetch()} className={actionButtonClass}>
                  {busy === 'refetch' ? 'Refetching...' : 'Refetch readable copy'}
                </button>
              ) : null}
            </div>
            {refetchError ? <p role="alert" className="mt-2 text-[13px] text-crimson">{refetchError}</p> : null}
          </div>
        ) : null}

        {article.is_saved && hasNote && !noteEditing ? (
          <div data-testid="saved-note-display" className="mt-4 flex items-start justify-between gap-3 rounded-lg border border-border-subtle bg-surface px-4 py-3 text-[13.5px] leading-[1.5] text-prose">
            <p className="whitespace-pre-wrap">{article.note}</p>
            {onUpdateNote ? (
              <button type="button" onClick={startNote} className={noteLinkClass}>Edit note</button>
            ) : null}
          </div>
        ) : null}

        {article.is_saved && noteEditing ? (
          <div className="mt-4 rounded-lg border border-border bg-canvas px-4 py-3">
            <textarea aria-label="Personal note" rows={3} value={noteDraft} onChange={(event) => setNoteDraft(event.target.value)} className="w-full resize-y rounded-md border border-border bg-canvas px-2.5 py-2 text-[13.5px] leading-[1.5] text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt" />
            <div className="mt-2 flex flex-wrap items-center gap-2">
              <button type="button" disabled={busy === 'note'} onClick={() => void saveNote(noteDraft.trim())} className={actionButtonClass}>
                {busy === 'note' ? 'Saving...' : 'Save note'}
              </button>
              <button type="button" disabled={busy === 'note'} onClick={() => { setNoteEditing(false); setActionError('') }} className={actionButtonClass}>Cancel</button>
              {hasNote ? (
                <button type="button" disabled={busy === 'note'} onClick={() => void saveNote('')} className={actionButtonClass}>Clear note</button>
              ) : null}
            </div>
          </div>
        ) : null}

        {hasContent ? (
          <div
            ref={proseRef}
            className="edition-prose edition-article-prose mt-4 max-w-[65ch]"
            onClick={(event) => {
              if (event.target instanceof HTMLImageElement) {
                event.preventDefault()
                event.stopPropagation()
                setViewerImage(event.target)
              }
            }}
            onKeyDown={(event) => {
              if (event.target instanceof HTMLImageElement && (event.key === 'Enter' || event.key === ' ')) {
                event.preventDefault()
                event.stopPropagation()
                setViewerImage(event.target)
              }
            }}
            dangerouslySetInnerHTML={{ __html: html }}
          />
        ) : (
          <p className="mt-4 text-sm text-muted">No content available.</p>
        )}

        {!embedded && voices ? (
          <StoryContextPanel
            storyKind="article"
            storyId={article.id}
            voices={voices}
            defaultCollapsed={defaultSourcesCollapsed}
            onLoadAllVoices={onLoadAllVoices}
            onMuteAccount={onMuteSocialAccount}
            onUnmuteAccount={onUnmuteSocialAccount}
          />
        ) : null}

        <div
          role="group"
          aria-label="Article actions"
          className="mt-5 flex flex-wrap items-center gap-2 border-t border-border-subtle pt-3.5"
        >
          {showFeedback && article.feed_kind !== 'manual' && (
            <>
              <button
                type="button"
                aria-pressed={article.feedback_value === 1}
                onClick={() => onFeedback(1)}
                className={actionButtonClass}
              >
                More like this
              </button>
              <button
                type="button"
                aria-pressed={article.feedback_value === -1}
                onClick={() => onFeedback(-1)}
                className={actionButtonClass}
              >
                Less like this
              </button>
            </>
          )}
          <button
            type="button"
            aria-pressed={article.is_saved}
            onClick={() => onToggleSave(!article.is_saved)}
            className={actionButtonClass}
          >
            {article.is_saved ? 'Saved' : 'Save'}
          </button>
          <button
            type="button"
            onClick={() => onToggleRead(!article.is_read)}
            className={actionButtonClass}
          >
            {article.is_read ? 'Mark unread' : 'Mark read'}
          </button>
          {article.is_saved && article.feed_kind === 'manual' && onRefetch ? (
            <button type="button" disabled={busy === 'refetch'} onClick={() => void refetch()} className={actionButtonClass}>Refetch</button>
          ) : null}
          {article.is_saved && !hasNote && !noteEditing && onUpdateNote ? (
            <button type="button" onClick={startNote} className={actionButtonClass}>Add note</button>
          ) : null}
          {article.feed_kind === 'manual' && onDeleteSaved ? (
            confirmDelete ? (
              <>
                <button type="button" disabled={busy === 'delete'} onClick={() => void deleteBookmark()} className={`${actionButtonClass} border-crimson bg-crimson-fill text-white hover:bg-crimson-fill-hover`}>
                  {busy === 'delete' ? 'Deleting...' : 'Confirm delete'}
                </button>
                <button type="button" disabled={busy === 'delete'} onClick={() => setConfirmDelete(false)} className={actionButtonClass}>Cancel</button>
              </>
            ) : (
              <button type="button" onClick={() => setConfirmDelete(true)} className={actionButtonClass}>Delete</button>
            )
          ) : null}
        </div>
        {actionError ? <p role="alert" className="mt-2 text-[13px] text-crimson">{actionError}</p> : null}
      </article>
      {viewerImage && <ImageViewer image={viewerImage} onClose={() => setViewerImage(null)} />}
    </div>
  )
}
