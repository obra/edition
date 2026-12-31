import { fireEvent, render, screen, within } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type {
  Edition,
  EditionSummary,
  EditionTopicBrief,
  SidebarData,
} from '../api/types'
import { FrontPage, type FrontPageProps } from './FrontPage'

// Local wall time so the masthead label is stable in every test timezone.
const PERIOD_END = new Date(2026, 10, 29, 9, 0, 0)

const EDITION_SUMMARY: EditionSummary = {
  id: 50,
  cadence: 'edition',
  title: 'Sunday, Nov 29 · Morning Edition',
  period_start: new Date(2026, 10, 29, 5, 0, 0).toISOString(),
  period_end: PERIOD_END.toISOString(),
  source_article_count: 14,
  created_at: new Date(2026, 10, 29, 9, 1, 0).toISOString(),
}

function makeBrief(
  overrides: Partial<EditionTopicBrief> = {},
): EditionTopicBrief {
  return {
    id: 10,
    edition_id: 50,
    topic_id: 1,
    topic_name: 'AI',
    topic_slug: 'ai',
    topic_source: 'auto',
    sort_order: 0,
    summary_md: 'AI briefing.',
    summary_html: '<p>AI briefing paragraph.</p>',
    cited_article_ids: [],
    story_count: 3,
    unread_count: 12,
    is_dimmed: false,
    feedback_value: 0,
    created_at: PERIOD_END.toISOString(),
    ...overrides,
  }
}

function makeEdition(overrides: Partial<Edition> = {}): Edition {
  return {
    ...EDITION_SUMMARY,
    summary_md: 'Top of the day.',
    summary_html:
      '<p>Top of the day: <a href="https://example.com/top-story">a big story</a>.</p><script>alert("x")</script>',
    topic_briefs: [
      makeBrief({
        id: 10,
        topic_id: 1,
        topic_name: 'AI',
        sort_order: 0,
        unread_count: 99,
        summary_html:
          '<p>AI briefing with <a href="https://example.com/ai-source">a source</a>.</p>',
      }),
      makeBrief({
        id: 11,
        topic_id: 2,
        topic_name: 'Climate',
        topic_slug: 'climate',
        sort_order: 1,
        unread_count: 0,
        summary_html: '<p>Climate briefing paragraph.</p>',
      }),
      makeBrief({
        id: 12,
        topic_id: 3,
        topic_name: 'Dimmed Topic',
        topic_slug: 'dimmed-topic',
        sort_order: 2,
        unread_count: 4,
        is_dimmed: true,
        summary_html: '<p>Muted briefing paragraph.</p>',
      }),
    ],
    ...overrides,
  }
}

const SIDEBAR: SidebarData = {
  all_unread: 12,
  saved_count: 0,
  topics: [
    {
      id: 1,
      slug: 'ai',
      name: 'AI',
      description: 'Machine intelligence',
      unread_count: 12,
      feedback_value: 0,
      is_dimmed: false,
      sort_score: 9,
    },
    {
      id: 2,
      slug: 'climate',
      name: 'Climate',
      description: 'Climate science and policy',
      unread_count: 0,
      feedback_value: 0,
      is_dimmed: false,
      sort_score: 5,
    },
    {
      id: 3,
      slug: 'dimmed-topic',
      name: 'Dimmed Topic',
      description: 'Hidden interest',
      unread_count: 4,
      feedback_value: 0,
      is_dimmed: true,
      sort_score: 3,
    },
  ],
  feeds: [],
  categories: [],
}

function baseProps(overrides: Partial<FrontPageProps> = {}): FrontPageProps {
  return {
    edition: makeEdition(),
    editionList: [EDITION_SUMMARY],
    selectedEditionId: null,
    editionLoading: false,
    generating: false,
    aiEnabled: true,
    sidebar: SIDEBAR,
    isOffline: false,
    onSelectTopic: vi.fn(),
    onSelectAllUnread: vi.fn(),
    onRefreshEdition: vi.fn(),
    onSelectEdition: vi.fn(),
    onMarkTopicRead: vi.fn(),
    onTopicFeedback: vi.fn(),
    ...overrides,
  }
}

describe('FrontPage', () => {
  it('renders the local dated masthead, sanitized blurb, and sourced topic cards with live unread counts', () => {
    const { container } = render(<FrontPage {...baseProps()} />)

    expect(screen.getByTestId('front-page')).toBeInTheDocument()
    expect(
      screen.getByRole('heading', {
        name: 'Sunday, Nov 29 · Morning Edition',
      }),
    ).toBeInTheDocument()

    const blurb = screen.getByTestId('front-page-blurb')
    expect(blurb).toHaveTextContent('Top of the day')
    const topLink = within(blurb).getByRole('link', { name: 'a big story' })
    expect(topLink).toHaveAttribute('href', 'https://example.com/top-story')
    expect(topLink).toHaveAttribute('target', '_blank')
    expect(topLink).toHaveAttribute('rel', 'noopener noreferrer')
    expect(container.querySelector('script')).toBeNull()

    const cards = screen.getAllByTestId('front-page-topic-card')
    expect(cards.map((card) => card.getAttribute('data-topic-id'))).toEqual([
      '1',
      '2',
    ])
    const aiCard = cards[0]
    expect(within(aiCard).getByText('AI')).toBeInTheDocument()
    // Live sidebar count wins over the snapshot stored on the edition brief.
    expect(within(aiCard).getByText('12 unread')).toBeInTheDocument()
    expect(within(aiCard).getByText(/AI briefing with/)).toBeInTheDocument()
    const aiSource = within(aiCard).getByRole('link', { name: 'a source' })
    expect(aiSource).toHaveAttribute('href', 'https://example.com/ai-source')
    expect(aiSource).toHaveAttribute('target', '_blank')
    expect(aiSource).toHaveAttribute('rel', 'noopener noreferrer')

    const climateCard = cards[1]
    expect(within(climateCard).getByText('Caught up')).toBeInTheDocument()
    expect(
      within(climateCard).getByText('Climate briefing paragraph.'),
    ).toBeInTheDocument()

    expect(
      screen.queryByTestId('front-page-muted-topic'),
    ).not.toBeInTheDocument()
    const mutedToggle = screen.getByRole('button', {
      name: /Muted topics \(1\)/,
    })
    expect(mutedToggle).toHaveAttribute('aria-expanded', 'false')
    fireEvent.click(mutedToggle)
    expect(mutedToggle).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByTestId('front-page-muted-topic')).toHaveTextContent(
      'Dimmed Topic',
    )
  })

  it('opens a topic from the header and from All N stories', () => {
    const props = baseProps()
    render(<FrontPage {...props} />)

    const cards = screen.getAllByTestId('front-page-topic-card')
    fireEvent.click(within(cards[0]).getByRole('button', { name: /^AI/ }))
    expect(props.onSelectTopic).toHaveBeenCalledWith(1)

    fireEvent.click(
      within(cards[1]).getByRole('button', { name: /All 3 stories/ }),
    )
    expect(props.onSelectTopic).toHaveBeenLastCalledWith(2)
    expect(props.onSelectTopic).toHaveBeenCalledTimes(2)
  })

  it('refreshes the edition and shows generating status while generating', () => {
    const props = baseProps()
    const { rerender } = render(<FrontPage {...props} />)

    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    expect(props.onRefreshEdition).toHaveBeenCalledTimes(1)

    rerender(<FrontPage {...baseProps({ generating: true })} />)
    expect(screen.getByRole('button', { name: 'Refresh' })).toBeDisabled()
    expect(screen.getByText('Building a fresh Edition...')).toBeInTheDocument()
  })

  it('switches to a past edition from the edition picker', () => {
    const older: EditionSummary = {
      ...EDITION_SUMMARY,
      id: 42,
      title: 'Saturday, Nov 28 · Evening Edition',
      period_start: new Date(2026, 10, 28, 14, 0, 0).toISOString(),
      period_end: new Date(2026, 10, 28, 18, 0, 0).toISOString(),
    }
    const props = baseProps({ editionList: [EDITION_SUMMARY, older] })
    render(<FrontPage {...props} />)

    const picker = screen.getByLabelText('Past editions')
    expect(picker).toHaveClass('text-base')
    fireEvent.change(picker, { target: { value: '42' } })
    expect(props.onSelectEdition).toHaveBeenCalledWith(42)

    fireEvent.change(picker, { target: { value: 'latest' } })
    expect(props.onSelectEdition).toHaveBeenLastCalledWith(null)
  })

  it('renders the topic directory with descriptions when AI is disabled and no edition exists', () => {
    const props = baseProps({
      edition: null,
      editionList: [],
      generating: false,
      aiEnabled: false,
      selectedEditionId: null,
    })
    render(<FrontPage {...props} />)

    expect(screen.queryByText(/Building your first Edition/)).not.toBeInTheDocument()
    expect(screen.queryByText(/Loading/)).not.toBeInTheDocument()

    const directory = screen.getByTestId('front-page-topic-directory')
    expect(within(directory).getByText('Machine intelligence')).toBeInTheDocument()
    expect(
      within(directory).getByText('Climate science and policy'),
    ).toBeInTheDocument()
    expect(within(directory).getByText('12 unread')).toBeInTheDocument()
    expect(within(directory).getByText('Caught up')).toBeInTheDocument()

    fireEvent.click(within(directory).getByRole('button', { name: /^AI/ }))
    expect(props.onSelectTopic).toHaveBeenCalledWith(1)
  })

  it('shows the building state with an All Unread jump and clickable topics while the first edition generates', () => {
    const props = baseProps({
      edition: null,
      editionList: [],
      generating: true,
      aiEnabled: true,
      selectedEditionId: null,
    })
    render(<FrontPage {...props} />)

    expect(screen.getByText('Building your first Edition...')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Open All Unread' }))
    expect(props.onSelectAllUnread).toHaveBeenCalledTimes(1)

    fireEvent.click(screen.getByRole('button', { name: /^Climate/ }))
    expect(props.onSelectTopic).toHaveBeenCalledWith(2)
  })

  it('marks a topic read from the footer and no longer shows More/Less', () => {
    const props = baseProps()
    render(<FrontPage {...props} />)

    const aiCard = screen.getAllByTestId('front-page-topic-card')[0]
    fireEvent.click(
      within(aiCard).getByRole('button', { name: 'Mark topic read' }),
    )
    expect(props.onMarkTopicRead).toHaveBeenCalledWith(1)
    expect(
      within(aiCard).queryByRole('button', { name: /More like/ }),
    ).toBeNull()
    expect(
      within(aiCard).queryByRole('button', { name: /Less like/ }),
    ).toBeNull()
    expect(
      within(aiCard).queryByRole('button', { name: 'Open topic' }),
    ).toBeNull()

    const climateCard = screen.getAllByTestId('front-page-topic-card')[1]
    expect(
      within(climateCard).queryByRole('button', { name: 'Mark topic read' }),
    ).not.toBeInTheDocument()
  })

  it('renders story lines under the bullets', () => {
    const story = {
      kind: 'cluster' as const,
      id: 7,
      headline: 'A big AI story',
      url: 'https://example.com/ai-story',
      source: 'The Verge',
      more_sources: [],
      bluesky: [],
    }
    const edition = makeEdition({
      topic_briefs: [
        makeBrief({
          summary_html: '<ul><li>First bullet</li><li>Second bullet</li></ul>',
          stories: [story, { ...story, id: 8, headline: 'Another AI story' }],
        }),
      ],
    })
    render(<FrontPage {...baseProps()} edition={edition} />)

    const card = screen.getByTestId('front-page-topic-card')
    expect(within(card).getByText('First bullet')).toBeInTheDocument()
    expect(within(card).getAllByTestId('front-page-story')).toHaveLength(2)
    expect(within(card).getByText('3 stories')).toBeInTheDocument()
  })

  it('renders a brief without a stories field', () => {
    const brief = makeBrief({ summary_html: '<p>Old paragraph brief.</p>' })
    delete (brief as Partial<EditionTopicBrief>).stories
    render(
      <FrontPage
        {...baseProps()}
        edition={makeEdition({ topic_briefs: [brief] })}
      />,
    )

    const card = screen.getByTestId('front-page-topic-card')
    expect(within(card).getByText('Old paragraph brief.')).toBeInTheDocument()
    expect(within(card).queryByTestId('front-page-story')).toBeNull()
  })
})
