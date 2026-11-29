import { act, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import { THEME_STORAGE_KEY, createThemeStore } from '../lib/theme'
import { ThemeToggle } from './ThemeToggle'

function makeStore(initial?: string) {
  const data = new Map<string, string>()
  if (initial) data.set(THEME_STORAGE_KEY, initial)
  const storage = {
    getItem: (key: string) => data.get(key) ?? null,
    setItem: (key: string, value: string) => {
      data.set(key, value)
    },
  }
  const store = createThemeStore({
    storage,
    mediaQuery: null,
    document,
    eventTarget: null,
  })
  return { store, data }
}

describe('ThemeToggle', () => {
  it('renders a labelled group of System / Light / Dark buttons', () => {
    const { store } = makeStore()
    render(<ThemeToggle store={store} />)

    const group = screen.getByRole('group', { name: 'Theme' })
    const buttons = within(group).getAllByRole('button')
    expect(buttons.map((button) => button.getAttribute('aria-label'))).toEqual([
      'System theme',
      'Light theme',
      'Dark theme',
    ])
    expect(screen.getByRole('button', { name: 'System theme' })).toHaveAttribute(
      'aria-pressed',
      'true',
    )
    expect(screen.getByRole('button', { name: 'Dark theme' })).toHaveAttribute(
      'aria-pressed',
      'false',
    )
  })

  it('reflects the stored preference', () => {
    const { store } = makeStore('dark')
    render(<ThemeToggle store={store} />)
    expect(screen.getByRole('button', { name: 'Dark theme' })).toHaveAttribute(
      'aria-pressed',
      'true',
    )
  })

  it('selecting an option persists it and applies data-theme', async () => {
    const user = userEvent.setup()
    const { store, data } = makeStore()
    render(<ThemeToggle store={store} />)

    await user.click(screen.getByRole('button', { name: 'Dark theme' }))

    expect(data.get(THEME_STORAGE_KEY)).toBe('dark')
    expect(document.documentElement.dataset.theme).toBe('dark')
    expect(screen.getByRole('button', { name: 'Dark theme' })).toHaveAttribute(
      'aria-pressed',
      'true',
    )
    expect(screen.getByRole('button', { name: 'System theme' })).toHaveAttribute(
      'aria-pressed',
      'false',
    )

    await user.click(screen.getByRole('button', { name: 'Light theme' }))
    expect(document.documentElement.dataset.theme).toBe('light')
  })

  it('re-renders when the preference changes elsewhere (e.g. the shortcut)', () => {
    const { store } = makeStore()
    render(<ThemeToggle store={store} />)

    act(() => {
      store.cyclePreference()
    })

    expect(screen.getByRole('button', { name: 'Light theme' })).toHaveAttribute(
      'aria-pressed',
      'true',
    )
  })
})
