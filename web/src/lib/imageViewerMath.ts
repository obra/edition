export interface Point {
  x: number
  y: number
}

export interface View extends Point {
  scale: number
}

export interface Size {
  width: number
  height: number
}

export function fitImage(image: Size, viewport: Size): Size {
  if (image.width <= 0 || image.height <= 0 || viewport.width <= 0 || viewport.height <= 0) {
    return { width: 0, height: 0 }
  }
  const ratio = Math.min(viewport.width / image.width, viewport.height / image.height)
  return { width: image.width * ratio, height: image.height * ratio }
}

export function clampView(view: View, image: Size, viewport: Size): View {
  const scale = Math.max(1, Math.min(5, view.scale))
  const limitX = Math.max(0, (image.width * scale - viewport.width) / 2)
  const limitY = Math.max(0, (image.height * scale - viewport.height) / 2)
  return {
    scale,
    x: limitX ? Math.max(-limitX, Math.min(limitX, view.x)) : 0,
    y: limitY ? Math.max(-limitY, Math.min(limitY, view.y)) : 0,
  }
}

// Coordinates are offsets from the stage content center; the image scales about its center.
export function zoomAround(
  view: View,
  scale: number,
  point: Point,
  image: Size,
  viewport: Size,
): View {
  const next = Math.max(1, Math.min(5, scale))
  const ratio = next / view.scale
  return clampView(
    {
      scale: next,
      x: point.x - (point.x - view.x) * ratio,
      y: point.y - (point.y - view.y) * ratio,
    },
    image,
    viewport,
  )
}
