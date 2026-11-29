import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react'
import type { TopicCreateInput, TopicPatch } from '../api/client'
import type { SidebarTopic, TopicPreview } from '../api/types'
import { formatAge } from '../lib/format'
import { safeExternalUrl } from '../lib/url'

export interface TopicManagerModalProps {
  open: boolean
  topics: SidebarTopic[]
  initialEditTopicId?: number | null
  onClose: () => void
  onCreateTopic: (input: TopicCreateInput) => Promise<void>
  onUpdateTopic: (id: number, patch: TopicPatch) => Promise<void>
  onDeleteTopic: (id: number) => Promise<void>
  onPreviewTopic?: (
    input: TopicCreateInput,
    opts?: { signal?: AbortSignal },
  ) => Promise<TopicPreview>
}

interface EditDraft {
  name: string
  prompt: string
}

interface PreviewState {
  loading: boolean
  result: TopicPreview | null
  error: string | null
  forKey: string | null
}

const EMPTY_PREVIEW: PreviewState = {
  loading: false,
  result: null,
  error: null,
  forKey: null,
}

function previewKey(name: string, prompt: string): string {
  return `${name.trim()}\0${prompt.trim()}`
}

function isAbortError(error: unknown): boolean {
  return error instanceof DOMException && error.name === 'AbortError'
}

function describeError(error: unknown): string {
  if (error instanceof Error && error.message) return error.message
  return 'Something went wrong. Please try again.'
}

function isCoarseTouchPointer(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false
  }
  return window.matchMedia('(pointer: coarse)').matches
}

const quietButton =
  'rounded-lg border border-border bg-canvas px-3 py-1.5 text-[13px] font-medium text-prose transition-colors duration-150 hover:bg-surface-hover hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt disabled:cursor-not-allowed disabled:opacity-50'

const rowActionButton =
  'rounded-md px-2 py-1 text-[13px] font-medium text-muted transition-colors duration-150 hover:bg-surface-hover hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt disabled:cursor-not-allowed disabled:opacity-50'

function TopicPreviewPanel({
  testId,
  state,
  currentKey,
}: {
  testId: string
  state: PreviewState
  currentKey: string
}) {
  if (!state.loading && !state.error && !state.result) {
    return null
  }

  const stale =
    Boolean(state.result && state.forKey && state.forKey !== currentKey)

  return (
    <div
      data-testid={testId}
      className="mt-3 min-w-0 overflow-hidden rounded-lg border border-border bg-canvas"
    >
      {state.loading ? (
        <p
          role="status"
          className="px-3.5 py-3 text-[13px] text-muted"
        >
          Scoring recent posts against this prompt...
        </p>
      ) : state.error ? (
        <p role="alert" className="px-3.5 py-3 text-[13px] text-crimson">
          {state.error}
        </p>
      ) : state.result ? (
        <div className="min-w-0">
          <div className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1 border-b border-border-subtle bg-surface/60 px-3.5 py-2 text-[12px] text-muted">
            <span className="font-medium text-prose tabular-nums">
              {state.result.matches.length === 0
                ? `No matching posts found in ${state.result.scanned_count} candidates`
                : `${state.result.matches.length} matching ${
                    state.result.matches.length === 1 ? 'post' : 'posts'
                  } from ${state.result.scanned_count} top candidates`}
            </span>
            <span className="shrink-0 tabular-nums text-subtle">
              Last {state.result.lookback_days}d · {state.result.total_recent} recent
            </span>
          </div>
          {stale ? (
            <p className="border-b border-border-subtle bg-amber-50/70 dark:bg-amber-save/10 px-3.5 py-1.5 text-[12px] text-amber-800 dark:text-amber-save">
              Prompt changed. Run preview again to refresh.
            </p>
          ) : null}
          {state.result.matches.length === 0 ? (
            <p className="px-3.5 py-3 text-[13px] text-muted">
              Try broadening your description or adding related keywords.
            </p>
          ) : (
            <ul className="max-h-64 divide-y divide-border-subtle overflow-y-auto overflow-x-hidden">
              {state.result.matches.map((article) => {
                const href = safeExternalUrl(article.url)
                const age = formatAge(article.published_at)
                const confidencePct = Math.round(article.confidence * 100)
                return (
                  <li key={article.id} className="min-w-0 px-3.5 py-2.5">
                    <div className="flex min-w-0 items-start justify-between gap-2">
                      {href ? (
                        <a
                          href={href}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="min-w-0 flex-1 break-words text-[13px] font-medium leading-snug text-ink transition-colors hover:text-cobalt"
                        >
                          {article.title}
                        </a>
                      ) : (
                        <span className="min-w-0 flex-1 break-words text-[13px] font-medium leading-snug text-ink">
                          {article.title}
                        </span>
                      )}
                      <span className="shrink-0 rounded bg-cobalt-soft px-1.5 py-0.5 text-[11px] font-medium tabular-nums text-cobalt">
                        {confidencePct}%
                      </span>
                    </div>
                    <p className="mt-0.5 truncate text-[12px] text-subtle">
                      {article.feed_title}
                      {age ? ` · ${age}` : ''}
                    </p>
                    {article.snippet ? (
                      <p className="mt-1 line-clamp-2 break-words text-[12px] leading-relaxed text-muted">
                        {article.snippet}
                      </p>
                    ) : null}
                  </li>
                )
              })}
            </ul>
          )}
        </div>
      ) : null}
    </div>
  )
}

export function TopicManagerModal({
  open,
  topics,
  initialEditTopicId = null,
  onClose,
  onCreateTopic,
  onUpdateTopic,
  onDeleteTopic,
  onPreviewTopic,
}: TopicManagerModalProps) {
  const [name, setName] = useState('')
  const [prompt, setPrompt] = useState('')
  const [creating, setCreating] = useState(false)
  const [statusMessage, setStatusMessage] = useState<string | null>(null)
  const [error, setError] = useState<string | null>(null)

  const [createPreview, setCreatePreview] = useState<PreviewState>(EMPTY_PREVIEW)
  const [editPreview, setEditPreview] = useState<PreviewState>(EMPTY_PREVIEW)

  const [editingTopicId, setEditingTopicId] = useState<number | null>(null)
  const [draft, setDraft] = useState<EditDraft | null>(null)
  const [saving, setSaving] = useState(false)
  const [confirmingDelete, setConfirmingDelete] = useState<number | null>(null)

  const dialogRef = useRef<HTMLDivElement>(null)
  const nameInputRef = useRef<HTMLInputElement>(null)
  const previousFocusRef = useRef<HTMLElement | null>(null)
  const createPreviewAbortRef = useRef<AbortController | null>(null)
  const editPreviewAbortRef = useRef<AbortController | null>(null)

  const { customTopics, autoTopics } = useMemo(() => {
    const manual: SidebarTopic[] = []
    const auto: SidebarTopic[] = []
    for (const topic of topics) {
      if (topic.source === 'manual') {
        manual.push(topic)
      } else {
        auto.push(topic)
      }
    }
    manual.sort((a, b) => a.name.localeCompare(b.name))
    auto.sort((a, b) => a.name.localeCompare(b.name))
    return { customTopics: manual, autoTopics: auto }
  }, [topics])

  function abortPreviews() {
    createPreviewAbortRef.current?.abort()
    createPreviewAbortRef.current = null
    editPreviewAbortRef.current?.abort()
    editPreviewAbortRef.current = null
  }

  useEffect(() => {
    if (!open) {
      abortPreviews()
      return
    }
    abortPreviews()
    setError(null)
    setStatusMessage(null)
    setName('')
    setPrompt('')
    setCreating(false)
    setSaving(false)
    setConfirmingDelete(null)
    setCreatePreview(EMPTY_PREVIEW)
    setEditPreview(EMPTY_PREVIEW)

    if (initialEditTopicId != null) {
      const target = topics.find(
        (topic) => topic.id === initialEditTopicId && topic.source === 'manual',
      )
      if (target) {
        setEditingTopicId(target.id)
        setDraft({
          name: target.name,
          prompt: target.prompt || target.description,
        })
        return
      }
    }
    setEditingTopicId(null)
    setDraft(null)
    // Reset only on open or target change so drafts survive sidebar refreshes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, initialEditTopicId])

  useEffect(() => {
    return () => {
      abortPreviews()
    }
  }, [])

  useEffect(() => {
    if (!open) return
    previousFocusRef.current =
      document.activeElement instanceof HTMLElement ? document.activeElement : null
    // Skip auto-focus on touch devices so opening the sheet does not pop the iOS
    // keyboard over the form or shift the visual viewport.
    if (isCoarseTouchPointer()) {
      return () => {
        previousFocusRef.current?.focus()
        previousFocusRef.current = null
      }
    }
    const focusTimer = window.setTimeout(() => {
      if (initialEditTopicId != null) {
        const editInput = dialogRef.current?.querySelector<HTMLElement>(
          '[aria-label="Edit topic name"]',
        )
        if (editInput) {
          editInput.focus()
          return
        }
      }
      nameInputRef.current?.focus()
    }, 0)
    return () => {
      window.clearTimeout(focusTimer)
      previousFocusRef.current?.focus()
      previousFocusRef.current = null
    }
  }, [open, initialEditTopicId])

  useEffect(() => {
    if (!open) return
    const handleKeyDown = (event: KeyboardEvent): void => {
      if (event.key === 'Tab') {
        const container = dialogRef.current
        if (!container) return
        const focusables = Array.from(
          container.querySelectorAll<HTMLElement>(
            'a[href], button:not([disabled]), textarea:not([disabled]), input:not([disabled]), select:not([disabled]), [tabindex]:not([tabindex="-1"])',
          ),
        )
        if (focusables.length === 0) return
        const first = focusables[0]
        const last = focusables[focusables.length - 1]
        if (event.shiftKey) {
          if (
            document.activeElement === first ||
            !container.contains(document.activeElement)
          ) {
            event.preventDefault()
            last.focus()
          }
        } else if (
          document.activeElement === last ||
          !container.contains(document.activeElement)
        ) {
          event.preventDefault()
          first.focus()
        }
        return
      }
      if (event.key !== 'Escape') return
      event.preventDefault()
      event.stopPropagation()
      if (confirmingDelete !== null) {
        setConfirmingDelete(null)
        return
      }
      if (editingTopicId !== null) {
        editPreviewAbortRef.current?.abort()
        editPreviewAbortRef.current = null
        setEditPreview(EMPTY_PREVIEW)
        setEditingTopicId(null)
        setDraft(null)
        return
      }
      onClose()
    }
    document.addEventListener('keydown', handleKeyDown)
    return () => document.removeEventListener('keydown', handleKeyDown)
  }, [open, confirmingDelete, editingTopicId, onClose])

  function startEditing(topic: SidebarTopic) {
    editPreviewAbortRef.current?.abort()
    editPreviewAbortRef.current = null
    setEditPreview(EMPTY_PREVIEW)
    setError(null)
    setStatusMessage(null)
    setConfirmingDelete(null)
    setEditingTopicId(topic.id)
    setDraft({
      name: topic.name,
      prompt: topic.prompt || topic.description,
    })
  }

  function stopEditing() {
    editPreviewAbortRef.current?.abort()
    editPreviewAbortRef.current = null
    setEditPreview(EMPTY_PREVIEW)
    setEditingTopicId(null)
    setDraft(null)
  }

  async function runPreview(
    rawName: string,
    rawPrompt: string,
    abortRef: React.MutableRefObject<AbortController | null>,
    setState: React.Dispatch<React.SetStateAction<PreviewState>>,
  ) {
    if (!onPreviewTopic) return
    const cleanName = rawName.trim()
    const cleanPrompt = rawPrompt.trim()
    if (!cleanName) {
      setError('Enter a topic name before previewing.')
      return
    }
    if (!cleanPrompt) {
      setError('Describe what posts belong in this topic before previewing.')
      return
    }
    if (typeof navigator !== 'undefined' && navigator.onLine === false) {
      setState({
        loading: false,
        result: null,
        error: 'Preview requires a connection to score recent posts.',
        forKey: null,
      })
      return
    }

    abortRef.current?.abort()
    const controller = new AbortController()
    abortRef.current = controller
    const key = previewKey(cleanName, cleanPrompt)

    setError(null)
    setState({
      loading: true,
      result: null,
      error: null,
      forKey: key,
    })

    try {
      const result = await onPreviewTopic(
        { name: cleanName, prompt: cleanPrompt },
        { signal: controller.signal },
      )
      if (abortRef.current !== controller) return
      setState({
        loading: false,
        result,
        error: null,
        forKey: key,
      })
    } catch (previewError) {
      if (isAbortError(previewError) || abortRef.current !== controller) {
        return
      }
      setState({
        loading: false,
        result: null,
        error: describeError(previewError),
        forKey: null,
      })
    }
  }

  async function handleCreate(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const cleanName = name.trim()
    const cleanPrompt = prompt.trim()
    if (!cleanName) {
      setError('Enter a topic name.')
      return
    }
    if (!cleanPrompt) {
      setError('Describe what posts belong in this topic.')
      return
    }
    createPreviewAbortRef.current?.abort()
    createPreviewAbortRef.current = null
    setCreating(true)
    setError(null)
    setStatusMessage(null)
    try {
      await onCreateTopic({ name: cleanName, prompt: cleanPrompt })
      setName('')
      setPrompt('')
      setCreatePreview(EMPTY_PREVIEW)
      setStatusMessage(
        `Created "${cleanName}". Scanning recent posts in the background...`,
      )
      if (!isCoarseTouchPointer()) {
        nameInputRef.current?.focus()
      }
    } catch (createError) {
      setError(describeError(createError))
    } finally {
      setCreating(false)
    }
  }

  async function handleSaveEdit(
    topic: SidebarTopic,
    event: FormEvent<HTMLFormElement>,
  ) {
    event.preventDefault()
    if (!draft) return
    const nextName = draft.name.trim()
    const nextPrompt = draft.prompt.trim()
    if (!nextName) {
      setError('Topic name cannot be empty.')
      return
    }
    if (!nextPrompt) {
      setError('Clustering prompt cannot be empty.')
      return
    }
    const patch: TopicPatch = {}
    if (nextName !== topic.name) {
      patch.name = nextName
    }
    const existingPrompt = topic.prompt || topic.description
    if (nextPrompt !== existingPrompt) {
      patch.prompt = nextPrompt
    }
    if (Object.keys(patch).length === 0) {
      stopEditing()
      return
    }

    editPreviewAbortRef.current?.abort()
    editPreviewAbortRef.current = null
    setSaving(true)
    setError(null)
    setStatusMessage(null)
    try {
      await onUpdateTopic(topic.id, patch)
      stopEditing()
      if (patch.prompt) {
        setStatusMessage(
          `Updated "${nextName}". Rescanning recent posts in the background...`,
        )
      }
    } catch (saveError) {
      setError(describeError(saveError))
    } finally {
      setSaving(false)
    }
  }

  async function handleDelete(topic: SidebarTopic) {
    setError(null)
    setStatusMessage(null)
    try {
      await onDeleteTopic(topic.id)
      setConfirmingDelete(null)
      if (editingTopicId === topic.id) {
        stopEditing()
      }
    } catch (deleteError) {
      setError(describeError(deleteError))
    }
  }

  if (!open) return null

  return (
    <div
      className="fixed inset-0 z-50 flex max-w-full items-center justify-center overflow-x-hidden bg-ink/35 dark:bg-black/60 safe-modal-backdrop backdrop-blur-[2px]"
      onClick={(event) => {
        if (event.target === event.currentTarget) onClose()
      }}
    >
      <div
        ref={dialogRef}
        role="dialog"
        aria-modal="true"
        aria-label="Manage topics"
        className="flex h-full w-full max-w-full min-w-0 flex-col overflow-hidden bg-canvas safe-modal-sheet shadow-2xl sm:h-[86dvh] sm:max-h-[780px] sm:max-w-2xl sm:rounded-xl sm:border sm:border-border"
      >
        {/* Header */}
        <div className="flex shrink-0 items-center justify-between gap-2 border-b border-border px-4 py-3.5 sm:px-5">
          <div className="flex min-w-0 flex-wrap items-baseline gap-x-2.5 gap-y-0.5">
            <h2 className="text-base font-semibold tracking-[-0.015em] text-ink">
              Manage topics
            </h2>
            <span className="text-[13px] tabular-nums text-muted">
              {customTopics.length} custom · {autoTopics.length} discovered
            </span>
          </div>
          <button
            type="button"
            aria-label="Close topic manager"
            onClick={onClose}
            className="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg text-lg leading-none text-muted transition-colors duration-150 hover:bg-surface-hover hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt"
          >
            &times;
          </button>
        </div>

        <div
          data-testid="topic-manager-body"
          className="min-w-0 flex-1 overflow-x-hidden overflow-y-auto"
        >
          {error ? (
            <div
              role="alert"
              className="flex items-center justify-between gap-3 border-b border-red-200 dark:border-crimson/30 bg-red-50 dark:bg-crimson/12 px-4 py-2.5 text-[13px] font-medium text-crimson sm:px-5"
            >
              <span className="min-w-0 break-words">{error}</span>
              <button
                type="button"
                aria-label="Dismiss error"
                onClick={() => setError(null)}
                className="shrink-0 rounded px-1.5 py-0.5 text-crimson transition-colors duration-150 hover:bg-red-100 dark:hover:bg-crimson/20"
              >
                &times;
              </button>
            </div>
          ) : null}

          {statusMessage ? (
            <p
              role="status"
              className="border-b border-border bg-cobalt-soft/60 px-4 py-2.5 text-[13px] font-medium text-cobalt sm:px-5"
            >
              {statusMessage}
            </p>
          ) : null}

          {/* Create custom prompt-driven topic */}
          <section
            aria-label="Create custom topic"
            className="min-w-0 border-b border-border bg-surface px-4 py-4 sm:px-5"
          >
            <h3 className="text-sm font-semibold text-ink">
              Add a custom topic
            </h3>
            <p className="mt-1 text-[13px] text-muted">
              Describe what belongs in this stream. Edition checks every incoming
              post and scans the last 14 days automatically.
            </p>
            <form
              onSubmit={(event) => void handleCreate(event)}
              className="mt-3.5 min-w-0 space-y-3"
            >
              <label className="block min-w-0 text-[13px] font-medium text-prose">
                Topic name
                <input
                  ref={nameInputRef}
                  type="text"
                  aria-label="Topic name"
                  placeholder="e.g. Mechanical keyboards, Outage postmortems"
                  value={name}
                  onChange={(event) => setName(event.target.value)}
                  className="mt-1 w-full min-w-0 rounded-lg border border-border bg-canvas px-3 py-1.5 text-base font-normal text-ink placeholder:text-subtle focus:border-cobalt focus:outline-none sm:text-sm"
                />
              </label>
              <label className="block min-w-0 text-[13px] font-medium text-prose">
                Clustering prompt
                <textarea
                  aria-label="Clustering prompt"
                  rows={3}
                  placeholder="Include posts about split ergonomic keyboards, QMK or ZMK firmware, custom keycaps, and DIY keyboard builds."
                  value={prompt}
                  onChange={(event) => setPrompt(event.target.value)}
                  className="mt-1 w-full min-w-0 resize-y rounded-lg border border-border bg-canvas px-3 py-2 text-base font-normal leading-relaxed text-ink placeholder:text-subtle focus:border-cobalt focus:outline-none sm:text-sm"
                />
              </label>
              <div className="flex flex-wrap items-center justify-end gap-2">
                {onPreviewTopic ? (
                  <button
                    type="button"
                    disabled={createPreview.loading || creating}
                    onClick={() =>
                      void runPreview(
                        name,
                        prompt,
                        createPreviewAbortRef,
                        setCreatePreview,
                      )
                    }
                    className={quietButton}
                  >
                    {createPreview.loading ? 'Previewing...' : 'Preview matches'}
                  </button>
                ) : null}
                <button
                  type="submit"
                  disabled={creating}
                  className="rounded-lg bg-cobalt-fill px-3.5 py-1.5 text-[13px] font-medium text-white transition-colors duration-150 hover:bg-cobalt-fill-hover disabled:cursor-not-allowed disabled:opacity-60"
                >
                  {creating ? 'Creating...' : 'Create topic'}
                </button>
              </div>
              <TopicPreviewPanel
                testId="create-topic-preview"
                state={createPreview}
                currentKey={previewKey(name, prompt)}
              />
            </form>
          </section>

          {/* Custom topics list */}
          <section className="min-w-0 border-b border-border">
            <div className="border-b border-border-subtle px-4 py-2.5 sm:px-5">
              <h3 className="text-sm font-semibold text-ink">
                Your custom topics
              </h3>
            </div>
            {customTopics.length === 0 ? (
              <p className="px-4 py-6 text-[13px] text-muted sm:px-5">
                No custom topics yet. Create one above to cluster posts around a
                specific subject or filter.
              </p>
            ) : (
              <ul className="min-w-0 divide-y divide-border-subtle">
                {customTopics.map((topic) => {
                  const editing = editingTopicId === topic.id && draft !== null
                  const confirming = confirmingDelete === topic.id
                  const displayPrompt = topic.prompt || topic.description

                  return (
                    <li
                      key={topic.id}
                      data-testid={`manage-topic-${topic.id}`}
                      className="min-w-0"
                    >
                      {editing ? (
                        <form
                          onSubmit={(event) => void handleSaveEdit(topic, event)}
                          className="min-w-0 border-l-2 border-l-cobalt bg-surface px-4 py-4 sm:px-5"
                        >
                          <label className="block min-w-0 text-[13px] font-medium text-prose">
                            Topic name
                            <input
                              type="text"
                              aria-label="Edit topic name"
                              value={draft.name}
                              onChange={(event) =>
                                setDraft((prev) =>
                                  prev ? { ...prev, name: event.target.value } : prev,
                                )
                              }
                              className="mt-1 w-full min-w-0 rounded-lg border border-border bg-canvas px-3 py-1.5 text-base font-normal text-ink focus:border-cobalt focus:outline-none sm:text-sm"
                            />
                          </label>
                          <label className="mt-3 block min-w-0 text-[13px] font-medium text-prose">
                            Clustering prompt
                            <textarea
                              aria-label="Edit clustering prompt"
                              rows={3}
                              value={draft.prompt}
                              onChange={(event) =>
                                setDraft((prev) =>
                                  prev ? { ...prev, prompt: event.target.value } : prev,
                                )
                              }
                              className="mt-1 w-full min-w-0 resize-y rounded-lg border border-border bg-canvas px-3 py-2 text-base font-normal leading-relaxed text-ink focus:border-cobalt focus:outline-none sm:text-sm"
                            />
                          </label>
                          <div className="mt-3.5 flex flex-wrap items-center justify-between gap-2">
                            <div className="flex flex-wrap items-center gap-2">
                              <button
                                type="submit"
                                disabled={saving}
                                className="rounded-lg bg-cobalt-fill px-3.5 py-1.5 text-[13px] font-medium text-white transition-colors duration-150 hover:bg-cobalt-fill-hover disabled:cursor-not-allowed disabled:opacity-60"
                              >
                                {saving ? 'Saving...' : 'Save'}
                              </button>
                              {onPreviewTopic ? (
                                <button
                                  type="button"
                                  disabled={editPreview.loading || saving}
                                  onClick={() =>
                                    void runPreview(
                                      draft.name,
                                      draft.prompt,
                                      editPreviewAbortRef,
                                      setEditPreview,
                                    )
                                  }
                                  className={quietButton}
                                >
                                  {editPreview.loading
                                    ? 'Previewing...'
                                    : 'Preview matches'}
                                </button>
                              ) : null}
                              <button
                                type="button"
                                onClick={stopEditing}
                                className={quietButton}
                              >
                                Cancel
                              </button>
                            </div>
                            <div className="flex items-center gap-1">
                              {confirming ? (
                                <>
                                  <button
                                    type="button"
                                    aria-label={`Confirm delete ${topic.name}`}
                                    onClick={() => void handleDelete(topic)}
                                    className="rounded-md bg-crimson-fill px-2.5 py-1 text-[13px] font-medium text-white transition-colors duration-150 hover:opacity-90"
                                  >
                                    Confirm
                                  </button>
                                  <button
                                    type="button"
                                    onClick={() => setConfirmingDelete(null)}
                                    className={rowActionButton}
                                  >
                                    Cancel
                                  </button>
                                </>
                              ) : (
                                <button
                                  type="button"
                                  aria-label={`Delete ${topic.name}`}
                                  onClick={() => setConfirmingDelete(topic.id)}
                                  className="rounded-md px-2 py-1 text-[13px] font-medium text-crimson transition-colors duration-150 hover:bg-red-50 dark:hover:bg-crimson/12"
                                >
                                  Delete
                                </button>
                              )}
                            </div>
                          </div>
                          <TopicPreviewPanel
                            testId="edit-topic-preview"
                            state={editPreview}
                            currentKey={previewKey(draft.name, draft.prompt)}
                          />
                        </form>
                      ) : (
                        <div className="flex min-w-0 items-start justify-between gap-3 px-4 py-3.5 transition-colors duration-150 hover:bg-surface/70 sm:gap-4 sm:px-5">
                          <div className="min-w-0 flex-1">
                            <div className="flex min-w-0 items-baseline gap-2">
                              <span
                                aria-hidden="true"
                                className="h-2 w-2 shrink-0 rounded-full bg-cobalt"
                              />
                              <p className="min-w-0 truncate text-sm font-medium text-ink">
                                {topic.name}
                              </p>
                              <span className="shrink-0 text-[13px] tabular-nums text-muted">
                                {topic.unread_count} unread
                              </span>
                            </div>
                            <p className="mt-1 break-words text-[13px] leading-relaxed text-muted">
                              {displayPrompt}
                            </p>
                          </div>
                          <div className="flex shrink-0 items-center gap-1">
                            <button
                              type="button"
                              aria-label={`Edit ${topic.name}`}
                              onClick={() => startEditing(topic)}
                              className={rowActionButton}
                            >
                              Edit
                            </button>
                            {confirming ? (
                              <>
                                <button
                                  type="button"
                                  aria-label={`Confirm delete ${topic.name}`}
                                  onClick={() => void handleDelete(topic)}
                                  className="rounded-md bg-crimson-fill px-2.5 py-1 text-[13px] font-medium text-white transition-colors duration-150 hover:opacity-90"
                                >
                                  Confirm
                                </button>
                                <button
                                  type="button"
                                  onClick={() => setConfirmingDelete(null)}
                                  className={rowActionButton}
                                >
                                  Cancel
                                </button>
                              </>
                            ) : (
                              <button
                                type="button"
                                aria-label={`Delete ${topic.name}`}
                                onClick={() => setConfirmingDelete(topic.id)}
                                className="rounded-md px-2 py-1 text-[13px] font-medium text-subtle transition-colors duration-150 hover:bg-red-50 dark:hover:bg-crimson/12 hover:text-crimson"
                              >
                                Delete
                              </button>
                            )}
                          </div>
                        </div>
                      )}
                    </li>
                  )
                })}
              </ul>
            )}
          </section>

          {/* Auto-discovered topics reference */}
          {autoTopics.length > 0 ? (
            <section className="min-w-0">
              <div className="border-b border-border-subtle px-4 py-2.5 sm:px-5">
                <h3 className="text-sm font-semibold text-ink">
                  Auto-discovered topics
                </h3>
                <p className="mt-0.5 text-[13px] text-muted">
                  Maintained automatically from your recent feeds. Use + and
                  &minus; in the sidebar to tune them.
                </p>
              </div>
              <ul className="min-w-0 divide-y divide-border-subtle">
                {autoTopics.map((topic) => (
                  <li
                    key={topic.id}
                    data-testid={`auto-topic-${topic.id}`}
                    className="flex min-w-0 items-baseline justify-between gap-3 px-4 py-2.5 sm:gap-4 sm:px-5"
                  >
                    <div className="min-w-0 flex-1">
                      <p className="truncate text-sm font-medium text-prose">
                        {topic.name}
                      </p>
                      {topic.description ? (
                        <p className="mt-0.5 truncate text-[13px] text-muted">
                          {topic.description}
                        </p>
                      ) : null}
                    </div>
                    <span className="shrink-0 text-[13px] tabular-nums text-subtle">
                      {topic.unread_count}
                    </span>
                  </li>
                ))}
              </ul>
            </section>
          ) : null}
        </div>
      </div>
    </div>
  )
}
