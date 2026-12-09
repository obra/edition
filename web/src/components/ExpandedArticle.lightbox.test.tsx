import { act, fireEvent, render, screen, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { Article } from '../api/types'
import { ExpandedArticle } from './ExpandedArticle'

const article = {
  id: 1,
  title: 'Article',
  feed_title: 'Feed',
  published_at: '2026-01-01',
  content_html: '<a href="https://example.com"><img src="https://example.com/p.jpg" alt="Photo"></a><a href="https://example.com/text">Text link</a>',
  extracted_html: '<img src="https://example.com/reader.jpg" alt="Reader photo">',
  extraction_status: 'ok',
  topics: [],
} as unknown as Article

function setup() {
  return render(
    <>
      <img src="/thumbnail.jpg" alt="Thumbnail" />
      <ExpandedArticle
        article={article}
        onToggleRead={vi.fn()}
        onToggleSave={vi.fn()}
        onFeedback={vi.fn()}
      />
    </>,
  )
}

function finishClose() {
  act(() => {
    vi.advanceTimersByTime(260)
  })
}

function configureStage(stage: HTMLDivElement, width: number, height: number) {
  Object.defineProperties(stage, {
    clientWidth: { configurable: true, value: width },
    clientHeight: { configurable: true, value: height },
  })
  vi.spyOn(stage, 'getBoundingClientRect').mockReturnValue({
    left: 0,
    top: 0,
    width,
    height,
    right: width,
    bottom: height,
    x: 0,
    y: 0,
    toJSON: () => ({}),
  })
}

describe('article image viewer', () => {
  beforeEach(() => vi.useFakeTimers())
  afterEach(() => {
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  it('opens reader and feed images, including linked images without navigating', () => {
    setup()
    fireEvent.click(screen.getByAltText('Thumbnail'))
    expect(screen.queryByRole('dialog')).toBeNull()
    fireEvent.click(screen.getByAltText('Reader photo'))
    expect(within(screen.getByRole('dialog')).getByAltText('Reader photo').getAttribute('src'))
      .toBe('https://example.com/reader.jpg')
    fireEvent.click(screen.getByRole('button', { name: 'Close image' }))
    finishClose()
    fireEvent.click(screen.getByRole('button', { name: 'Feed view' }))
    const image = screen.getByAltText('Photo')
    const click = new MouseEvent('click', { bubbles: true, cancelable: true })
    act(() => {
      expect(image.dispatchEvent(click)).toBe(false)
    })
    expect(within(screen.getByRole('dialog')).getByAltText('Photo').getAttribute('src'))
      .toBe('https://example.com/p.jpg')
    expect(screen.getByText('Text link').closest('a')?.getAttribute('href'))
      .toBe('https://example.com/text')
  })

  it('keeps portal touch pointer events out of ancestor swipe handlers', () => {
    const handlers = {
      onPointerDown: vi.fn(),
      onPointerMove: vi.fn(),
      onPointerUp: vi.fn(),
      onPointerCancel: vi.fn(),
    }
    render(
      <div {...handlers}>
        <ExpandedArticle article={article} onToggleRead={vi.fn()} onToggleSave={vi.fn()} onFeedback={vi.fn()} />
      </div>,
    )
    fireEvent.click(screen.getByAltText('Reader photo'))
    const image = within(screen.getByRole('dialog')).getByAltText('Reader photo')
    for (const type of ['pointerdown', 'pointermove', 'pointerup', 'pointercancel']) {
      const event = new MouseEvent(type, { bubbles: true, clientX: 10, clientY: 10 })
      Object.defineProperties(event, {
        pointerType: { value: 'touch' },
        pointerId: { value: 1 },
      })
      fireEvent(image, event)
    }
    expect(Object.values(handlers).map((handler) => handler.mock.calls.length)).toEqual([0, 0, 0, 0])
  })

  it.each(['button', 'escape', 'backdrop'])('closes with %s', (method) => {
    document.body.style.overflow = 'auto'
    setup()
    const source = screen.getByAltText('Reader photo')
    source.focus()
    fireEvent.keyDown(source, { key: 'Enter' })
    const dialog = screen.getByRole('dialog')
    const globalHandler = vi.fn()
    window.addEventListener('keydown', globalHandler)
    if (method === 'button') {
      expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Close image' }))
      expect(document.body.style.overflow).toBe('hidden')
      fireEvent.keyDown(document.activeElement!, { key: 'j' })
      expect(globalHandler).not.toHaveBeenCalled()
    }
    if (method === 'button') fireEvent.click(screen.getByRole('button', { name: 'Close image' }))
    if (method === 'escape') fireEvent.keyDown(document.activeElement!, { key: 'Escape' })
    if (method === 'backdrop') fireEvent.click(dialog.querySelector('.image-viewer-stage')!)
    if (method === 'escape') expect(globalHandler).not.toHaveBeenCalled()
    finishClose()
    expect(screen.queryByRole('dialog')).toBeNull()
    if (method === 'button') {
      expect(document.activeElement).toBe(source)
      expect(document.body.style.overflow).toBe('auto')
    }
    window.removeEventListener('keydown', globalHandler)
    document.body.style.overflow = ''
  })

  it('fits the loaded image within stage padding and recalculates on resize', () => {
    setup()
    fireEvent.click(screen.getByAltText('Reader photo'))
    const dialog = screen.getByRole('dialog')
    const stage = dialog.querySelector('.image-viewer-stage') as HTMLDivElement
    const image = within(dialog).getByAltText('Reader photo') as HTMLImageElement
    configureStage(stage, 624, 424)
    stage.style.padding = '12px'
    Object.defineProperties(image, {
      naturalWidth: { value: 150 },
      naturalHeight: { value: 100 },
    })
    fireEvent.load(image)
    expect(image.style.width).toBe('600px')
    expect(image.style.height).toBe('400px')
    Object.defineProperty(stage, 'clientWidth', { configurable: true, value: 324 })
    fireEvent.resize(window)
    expect(image.style.width).toBe('300px')
    expect(image.style.height).toBe('200px')
  })

  it('fits an already complete cached image on mount', () => {
    vi.spyOn(HTMLImageElement.prototype, 'complete', 'get').mockReturnValue(true)
    vi.spyOn(HTMLImageElement.prototype, 'naturalWidth', 'get').mockReturnValue(150)
    vi.spyOn(HTMLImageElement.prototype, 'naturalHeight', 'get').mockReturnValue(100)
    vi.spyOn(HTMLElement.prototype, 'clientWidth', 'get').mockReturnValue(600)
    vi.spyOn(HTMLElement.prototype, 'clientHeight', 'get').mockReturnValue(400)
    setup()
    fireEvent.click(screen.getByAltText('Reader photo'))
    const image = within(screen.getByRole('dialog')).getByAltText('Reader photo') as HTMLImageElement
    expect(image.style.width).toBe('600px')
    expect(image.style.height).toBe('400px')
  })

  it('supports keyboard, wheel, and double-click zoom', () => {
    setup()
    fireEvent.click(screen.getByAltText('Reader photo'))
    const dialog = screen.getByRole('dialog')
    const stage = dialog.querySelector('.image-viewer-stage') as HTMLDivElement
    const image = within(dialog).getByAltText('Reader photo') as HTMLImageElement
    configureStage(stage, 200, 200)
    Object.defineProperties(image, {
      naturalWidth: { value: 200 },
      naturalHeight: { value: 200 },
    })
    fireEvent.load(image)
    fireEvent.keyDown(document.activeElement!, { key: '+' })
    expect(image.style.transform).toContain('scale(1.25)')
    fireEvent.keyDown(document.activeElement!, { key: '0' })
    fireEvent.wheel(stage, { deltaY: -100, clientX: 100, clientY: 100 })
    expect(image.style.transform).not.toContain('scale(1)')
    fireEvent.keyDown(document.activeElement!, { key: '0' })
    fireEvent.doubleClick(image, { clientX: 100, clientY: 100 })
    expect(image.style.transform).toContain('scale(2.5)')
  })

  it('waits for the overlay opacity transition rather than a child transition', () => {
    setup()
    fireEvent.click(screen.getByAltText('Reader photo'))
    const dialog = screen.getByRole('dialog')
    fireEvent.click(screen.getByRole('button', { name: 'Close image' }))
    act(() => {
      vi.advanceTimersByTime(160)
    })
    expect(screen.getByRole('dialog')).toBeTruthy()
    const childTransition = new Event('transitionend', { bubbles: true })
    Object.defineProperty(childTransition, 'propertyName', { value: 'opacity' })
    fireEvent(dialog.querySelector('.image-viewer-stage')!, childTransition)
    expect(screen.getByRole('dialog')).toBeTruthy()
    const overlayTransition = new Event('transitionend', { bubbles: true })
    Object.defineProperty(overlayTransition, 'propertyName', { value: 'opacity' })
    fireEvent(dialog, overlayTransition)
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('does not toggle twice when a touch double tap produces a double click', () => {
    setup()
    fireEvent.click(screen.getByAltText('Reader photo'))
    const dialog = screen.getByRole('dialog')
    const image = within(dialog).getByAltText('Reader photo') as HTMLImageElement
    const pointer = (type: string) => {
      const event = new MouseEvent(type, { bubbles: true, clientX: 10, clientY: 10 })
      Object.defineProperties(event, {
        pointerType: { value: 'touch' },
        pointerId: { value: 1 },
      })
      fireEvent(image, event)
    }
    fireEvent.keyDown(document.activeElement!, { key: '+' })
    pointer('pointerdown')
    pointer('pointerup')
    pointer('pointerdown')
    pointer('pointerup')
    expect(image.style.transform).toContain('scale(1)')
    fireEvent.doubleClick(image, { clientX: 10, clientY: 10 })
    expect(image.style.transform).toContain('scale(1)')
  })

  it('traps tab and opens with space', () => {
    setup()
    const source = screen.getByAltText('Reader photo')
    fireEvent.keyDown(source, { key: ' ' })
    fireEvent.keyDown(document.activeElement!, { key: 'Tab', shiftKey: true })
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Close image' }))
  })
})
