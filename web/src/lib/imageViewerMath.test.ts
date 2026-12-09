import { describe, expect, it } from 'vitest'
import { clampView, fitImage, zoomAround } from './imageViewerMath'

describe('image viewer geometry', () => {
  const image = { width: 200, height: 200 }
  const viewport = { width: 200, height: 200 }

  it('fits small and large images while preserving aspect ratio', () => {
    expect(fitImage(
      { width: 150, height: 100 },
      { width: 600, height: 400 },
    )).toEqual({ width: 600, height: 400 })
    expect(fitImage(
      { width: 1200, height: 400 },
      { width: 600, height: 400 },
    )).toEqual({ width: 600, height: 200 })
    expect(fitImage({ width: 0, height: 100 }, viewport)).toEqual({ width: 0, height: 0 })
  })

  it('keeps the image point under the cursor when zooming', () => {
    const view = zoomAround(
      { x: 0, y: 0, scale: 1 },
      2,
      { x: 40, y: -30 },
      image,
      viewport,
    )
    expect(view).toEqual({ x: -40, y: 30, scale: 2 })
  })

  it('clamps edges and centers dimensions smaller than the viewport', () => {
    expect(clampView(
      { x: 500, y: -500, scale: 2 },
      { width: 200, height: 50 },
      viewport,
    )).toEqual({ x: 100, y: 0, scale: 2 })
  })

  it('limits zoom to fit through five times fit', () => {
    const initial = { x: 0, y: 0, scale: 1 }
    const center = { x: 0, y: 0 }
    expect(zoomAround(initial, 0.2, center, image, viewport).scale).toBe(1)
    expect(zoomAround(initial, 10, center, image, viewport).scale).toBe(5)
  })
})
