import { fireEvent, render, screen, within } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import type { FrontPageStory } from '../api/types'
import { FrontPageStoryList, joinWithAnd } from './FrontPageStoryList'

const LEAD: FrontPageStory = {
  kind: 'cluster',
  id: 4493,
  headline: 'Trump orders US military strike on Cuba',
  url: 'https://www.nytimes.com/cuba',
  source: 'New York Times',
  summary: 'Speaking from Mar-a-Lago, Trump called the strike "completely successful."',
  image_url: 'https://static.example.com/cuba.jpg',
  more_sources: [
    { name: 'Slashdot', url: 'https://slashdot.org/cuba' },
    { name: 'Washington Post', url: 'https://www.washingtonpost.com/cuba' },
  ],
  bluesky: [
    { handle: 'cathygellis', url: 'https://bsky.app/profile/cathygellis.bsky.social/post/1' },
    { handle: 'attackerman', url: 'https://bsky.app/profile/attackerman.bsky.social/post/2' },
    { handle: 'faineg.com', url: 'https://bsky.app/profile/faineg.com/post/3' },
  ],
}

const SECOND: FrontPageStory = {
  kind: 'article',
  id: 77,
  headline: 'Democrats push to reshape the Supreme Court',
  url: 'https://example.com/court',
  source: 'example.com',
  summary: 'Should never show on a non-lead story.',
  more_sources: [],
  bluesky: [],
}

describe('FrontPageStoryList', () => {
  it('renders source, headline link, More and Bluesky lines in new tabs', () => {
    render(<FrontPageStoryList stories={[LEAD]} />)
    const story = screen.getByTestId('front-page-story')
    expect(within(story).getByText('New York Times:')).toBeInTheDocument()

    const headline = within(story).getByRole('link', { name: LEAD.headline })
    expect(headline).toHaveAttribute('href', LEAD.url)
    expect(headline).toHaveAttribute('target', '_blank')
    expect(headline).toHaveAttribute('rel', 'noopener noreferrer')
    expect(within(story).getByText(/Speaking from Mar-a-Lago/)).toBeInTheDocument()

    expect(within(story).getByTestId('front-page-story-more')).toHaveTextContent(
      'More: Slashdot, Washington Post',
    )
    expect(within(story).getByTestId('front-page-story-bluesky')).toHaveTextContent(
      'Bluesky: @cathygellis, @attackerman, and @faineg.com',
    )
    for (const link of within(story).getAllByRole('link')) {
      expect(link).toHaveAttribute('target', '_blank')
      expect(link).toHaveAttribute('rel', 'noopener noreferrer')
    }
  })

  it('omits empty More and Bluesky lines and shows no summary on non-lead stories', () => {
    render(<FrontPageStoryList stories={[LEAD, SECOND]} />)
    const second = screen.getAllByTestId('front-page-story')[1]
    expect(within(second).queryByTestId('front-page-story-more')).toBeNull()
    expect(within(second).queryByTestId('front-page-story-bluesky')).toBeNull()
    expect(within(second).queryByText(/Should never show/)).toBeNull()
    expect(within(second).queryByRole('img')).toBeNull()
  })

  it('shows up to 8 outlets without a toggle', () => {
    const eight = Array.from({ length: 8 }, (_, i) => ({ name: `Outlet ${i + 1}`, url: `https://o${i + 1}.example.com/x` }))
    render(<FrontPageStoryList stories={[{ ...SECOND, more_sources: eight }]} />)
    const more = screen.getByTestId('front-page-story-more')
    expect(within(more).getAllByRole('link')).toHaveLength(8)
    expect(within(more).queryByRole('button')).toBeNull()
  })

  it('caps long More lines at 6 with an in-place "+N more" toggle', () => {
    const many = Array.from({ length: 17 }, (_, i) => ({ name: `Outlet ${i + 1}`, url: `https://o${i + 1}.example.com/x` }))
    render(<FrontPageStoryList stories={[{ ...SECOND, more_sources: many }]} />)
    const more = screen.getByTestId('front-page-story-more')
    expect(within(more).getAllByRole('link')).toHaveLength(6)
    expect(more).toHaveTextContent('More: Outlet 1, Outlet 2, Outlet 3, Outlet 4, Outlet 5, Outlet 6, +11 more')

    const toggle = within(more).getByRole('button', { name: '+11 more' })
    expect(toggle).toHaveAttribute('aria-expanded', 'false')
    fireEvent.click(toggle)
    expect(within(more).getAllByRole('link')).toHaveLength(17)
    expect(more).toHaveTextContent('Outlet 17')

    const less = within(more).getByRole('button', { name: 'less' })
    expect(less).toHaveAttribute('aria-expanded', 'true')
    fireEvent.click(less)
    expect(within(more).getAllByRole('link')).toHaveLength(6)
  })

  it('renders nothing for an empty list', () => {
    const { container } = render(<FrontPageStoryList stories={[]} />)
    expect(container).toBeEmptyDOMElement()
  })

  it('drops the link when the URL is unsafe', () => {
    render(<FrontPageStoryList stories={[{ ...SECOND, url: 'javascript:alert(1)' }]} />)
    expect(screen.getByText(SECOND.headline)).toBeInTheDocument()
    expect(screen.queryByRole('link', { name: SECOND.headline })).toBeNull()
  })
})

describe('joinWithAnd', () => {
  it('formats one, two and three items', () => {
    expect(joinWithAnd(['a'])).toBe('a')
    expect(joinWithAnd(['a', 'b'])).toBe('a and b')
    expect(joinWithAnd(['a', 'b', 'c'])).toBe('a, b, and c')
  })
})
