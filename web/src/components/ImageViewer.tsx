import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type JSX,
  type PointerEvent as ReactPointerEvent,
} from 'react'
import { createPortal } from 'react-dom'
import { clampView, fitImage, zoomAround, type Point, type Size, type View } from '../lib/imageViewerMath'
import { IconClose } from './Icons'

interface Props {
  image: HTMLImageElement
  onClose: () => void
}

const initialView: View = { x: 0, y: 0, scale: 1 }
const emptySize: Size = { width: 0, height: 0 }

function midpoint(a: Point, b: Point): Point {
  return { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 }
}

function distance(a: Point, b: Point): number {
  return Math.hypot(a.x - b.x, a.y - b.y)
}

export function ImageViewer({ image, onClose }: Props): JSX.Element {
  const stageRef = useRef<HTMLDivElement>(null)
  const imageRef = useRef<HTMLImageElement>(null)
  const closeButtonRef = useRef<HTMLButtonElement>(null)
  const activePointers = useRef(new Map<number, Point>())
  const pointerStart = useRef<Point | null>(null)
  const pointerMoved = useRef(false)
  const lastPointerType = useRef('')
  const lastTap = useRef<{ time: number; point: Point } | null>(null)
  const viewRef = useRef<View>(initialView)
  const fittedSizeRef = useRef<Size>(emptySize)
  const [view, setView] = useState(initialView)
  const [fittedSize, setFittedSize] = useState<Size>(emptySize)
  const [phase, setPhase] = useState<'enter' | 'open' | 'close'>('enter')
  const closing = useRef(false)
  const closeTimeout = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)

  const commitView = useCallback((next: View) => {
    viewRef.current = next
    setView(next)
  }, [])

  const stageGeometry = useCallback(() => {
    const stage = stageRef.current!
    const rect = stage.getBoundingClientRect()
    const style = getComputedStyle(stage)
    const left = parseFloat(style.paddingLeft) || 0
    const right = parseFloat(style.paddingRight) || 0
    const top = parseFloat(style.paddingTop) || 0
    const bottom = parseFloat(style.paddingBottom) || 0
    return {
      viewport: {
        width: Math.max(0, stage.clientWidth - left - right),
        height: Math.max(0, stage.clientHeight - top - bottom),
      },
      center: {
        x: rect.left + (rect.width + left - right) / 2,
        y: rect.top + (rect.height + top - bottom) / 2,
      },
    }
  }, [])

  // View offsets are relative to the content center, with transform-origin at the image center.
  const stagePoint = useCallback((x: number, y: number): Point => {
    const { center } = stageGeometry()
    return { x: x - center.x, y: y - center.y }
  }, [stageGeometry])

  const updateFit = useCallback(() => {
    const picture = imageRef.current
    if (!picture) return
    const { viewport } = stageGeometry()
    const next = fitImage(
      { width: picture.naturalWidth, height: picture.naturalHeight },
      viewport,
    )
    fittedSizeRef.current = next
    setFittedSize(next)
    commitView(clampView(viewRef.current, next, viewport))
  }, [commitView, stageGeometry])

  const zoom = useCallback((scale: number, point: Point) => {
    const { viewport } = stageGeometry()
    commitView(zoomAround(viewRef.current, scale, point, fittedSizeRef.current, viewport))
  }, [commitView, stageGeometry])

  const finishClose = useCallback(() => {
    if (!closing.current) return
    clearTimeout(closeTimeout.current)
    onClose()
  }, [onClose])

  const close = useCallback(() => {
    if (closing.current) return
    closing.current = true
    setPhase('close')
    closeTimeout.current = setTimeout(finishClose, 260)
  }, [finishClose])

  useEffect(() => {
    const previousOverflow = document.body.style.overflow
    document.body.style.overflow = 'hidden'
    closeButtonRef.current?.focus()
    const frame = requestAnimationFrame(() => {
      if (!closing.current) setPhase('open')
    })
    return () => {
      cancelAnimationFrame(frame)
      clearTimeout(closeTimeout.current)
      document.body.style.overflow = previousOverflow
      if (image.isConnected) image.focus()
    }
  }, [image])

  useEffect(() => {
    // Capture before the app's global keyboard shortcuts, including during the fade-out.
    const handleKeyDown = (event: KeyboardEvent) => {
      event.stopImmediatePropagation()
      if (event.key === 'Escape') {
        event.preventDefault()
        close()
      } else if (event.key === 'Tab') {
        event.preventDefault()
        closeButtonRef.current?.focus()
      } else if (event.key === '+' || event.key === '=') {
        event.preventDefault()
        zoom(viewRef.current.scale * 1.25, { x: 0, y: 0 })
      } else if (event.key === '-') {
        event.preventDefault()
        zoom(viewRef.current.scale / 1.25, { x: 0, y: 0 })
      } else if (event.key === '0') {
        event.preventDefault()
        commitView(initialView)
      }
    }
    window.addEventListener('keydown', handleKeyDown, true)
    return () => {
      window.removeEventListener('keydown', handleKeyDown, true)
    }
  }, [close, commitView, zoom])

  useEffect(() => {
    const stage = stageRef.current!
    const handleWheel = (event: WheelEvent) => {
      event.preventDefault()
      zoom(
        viewRef.current.scale * Math.exp(-event.deltaY * 0.002),
        stagePoint(event.clientX, event.clientY),
      )
    }
    stage.addEventListener('wheel', handleWheel, { passive: false })
    window.addEventListener('resize', updateFit)
    if (imageRef.current?.complete) updateFit()
    return () => {
      stage.removeEventListener('wheel', handleWheel)
      window.removeEventListener('resize', updateFit)
    }
  }, [stagePoint, updateFit, zoom])

  const toggleZoom = (point: Point) => {
    zoom(viewRef.current.scale > 1 ? 1 : 2.5, point)
  }

  const handlePointerDown = (event: ReactPointerEvent<HTMLDivElement>) => {
    lastPointerType.current = event.pointerType
    if (event.pointerType === 'mouse' && event.button !== 0) return
    event.preventDefault()
    const target = event.target as Element
    target.setPointerCapture?.(event.pointerId)
    if (activePointers.current.size === 0) {
      pointerMoved.current = false
      pointerStart.current = { x: event.clientX, y: event.clientY }
    }
    activePointers.current.set(event.pointerId, { x: event.clientX, y: event.clientY })
    if (activePointers.current.size > 1) pointerMoved.current = true
  }

  const handlePointerMove = (event: ReactPointerEvent<HTMLDivElement>) => {
    const previousPoint = activePointers.current.get(event.pointerId)
    if (!previousPoint) return
    event.preventDefault()
    const before = [...activePointers.current.values()]
    const nextPoint = { x: event.clientX, y: event.clientY }
    if (pointerStart.current && distance(nextPoint, pointerStart.current) > 4) {
      pointerMoved.current = true
    }
    activePointers.current.set(event.pointerId, nextPoint)
    const after = [...activePointers.current.values()]
    const { viewport } = stageGeometry()
    if (before.length === 2 && after.length === 2) {
      const previousMidpoint = midpoint(before[0], before[1])
      const currentMidpoint = midpoint(after[0], after[1])
      const scale = viewRef.current.scale * distance(after[0], after[1]) / (distance(before[0], before[1]) || 1)
      const nextView = zoomAround(
        viewRef.current,
        scale,
        stagePoint(previousMidpoint.x, previousMidpoint.y),
        fittedSizeRef.current,
        viewport,
      )
      commitView(clampView({
        ...nextView,
        x: nextView.x + currentMidpoint.x - previousMidpoint.x,
        y: nextView.y + currentMidpoint.y - previousMidpoint.y,
      }, fittedSizeRef.current, viewport))
    } else if (before.length === 1 && viewRef.current.scale > 1) {
      commitView(clampView({
        ...viewRef.current,
        x: viewRef.current.x + nextPoint.x - previousPoint.x,
        y: viewRef.current.y + nextPoint.y - previousPoint.y,
      }, fittedSizeRef.current, viewport))
    }
  }

  const handlePointerUp = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (!activePointers.current.has(event.pointerId)) return
    activePointers.current.delete(event.pointerId)
    if (event.pointerType === 'touch' && !pointerMoved.current && activePointers.current.size === 0) {
      const point = { x: event.clientX, y: event.clientY }
      const now = Date.now()
      const previousTap = lastTap.current
      if (previousTap && now - previousTap.time < 300 && distance(point, previousTap.point) < 30) {
        toggleZoom(stagePoint(point.x, point.y))
        lastTap.current = null
        pointerMoved.current = true
      } else {
        lastTap.current = { time: now, point }
      }
    }
  }

  return createPortal(
    <div
      role="dialog"
      aria-modal="true"
      aria-label={image.alt || 'Image viewer'}
      className={`image-viewer image-viewer--${phase}`}
      onPointerDown={(event) => event.stopPropagation()}
      onPointerMove={(event) => event.stopPropagation()}
      onPointerUp={(event) => event.stopPropagation()}
      onPointerCancel={(event) => event.stopPropagation()}
      onTransitionEnd={(event) => {
        if (event.target === event.currentTarget && event.propertyName === 'opacity') finishClose()
      }}
    >
      <div
        ref={stageRef}
        className="image-viewer-stage safe-modal-centered"
        style={{ cursor: view.scale === 1 ? 'zoom-in' : activePointers.current.size ? 'grabbing' : 'grab' }}
        onPointerDown={handlePointerDown}
        onPointerMove={handlePointerMove}
        onPointerUp={handlePointerUp}
        onPointerCancel={(event) => {
          activePointers.current.delete(event.pointerId)
          pointerMoved.current = true
        }}
        onDoubleClick={(event) => {
          event.preventDefault()
          if (lastPointerType.current !== 'touch') toggleZoom(stagePoint(event.clientX, event.clientY))
        }}
        onClick={(event) => {
          if (event.target === event.currentTarget && !pointerMoved.current) close()
        }}
      >
        <img
          ref={imageRef}
          src={image.getAttribute('src') ?? ''}
          alt={image.alt}
          referrerPolicy="no-referrer"
          draggable={false}
          onLoad={updateFit}
          style={{
            width: fittedSize.width || undefined,
            height: fittedSize.height || undefined,
            transform: `translate(${view.x}px, ${view.y}px) scale(${view.scale})`,
          }}
        />
      </div>
      <button
        ref={closeButtonRef}
        type="button"
        aria-label="Close image"
        onClick={close}
        className="image-viewer-close focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt"
      >
        <span className="edition-glass-orb">
          <IconClose />
        </span>
      </button>
    </div>,
    document.body,
  )
}
