package model

import (
	"context"
	"time"
)

// Prompt keys identify every LLM generation prompt a user can override.
const (
	PromptStoryOverview     = "story_overview"
	PromptEditionBlurb      = "edition_blurb"
	PromptEditionTopicBrief = "edition_topic_brief"
	PromptTopicDiscover     = "topic_discover"
	PromptSocialStoryMatch  = "social_story_match"
)

// PromptSpec describes one editable LLM prompt and its built-in default.
type PromptSpec struct {
	Key            string `json:"key"`
	Title          string `json:"title"`
	Description    string `json:"description"`
	OutputContract string `json:"output_contract"`
	DefaultPrompt  string `json:"default_prompt"`
}

// PromptSetting is one prompt spec merged with its stored override, if any.
type PromptSetting struct {
	Key            string     `json:"key"`
	Title          string     `json:"title"`
	Description    string     `json:"description"`
	OutputContract string     `json:"output_contract"`
	DefaultPrompt  string     `json:"default_prompt"`
	Prompt         string     `json:"prompt"`
	IsCustom       bool       `json:"is_custom"`
	UpdatedAt      *time.Time `json:"updated_at,omitempty"`
}

// PromptResolver returns the effective instructions for key, falling back to
// the built-in default when no override exists.
type PromptResolver interface {
	ResolvePrompt(ctx context.Context, key string) (string, error)
}

const storyOverviewPrompt = `You write clear, neutral journalistic summaries that tell the actual story synthesized from multiple sources.
Return only a JSON object with "headline" and "overview_md" fields.
- headline: a concise, factual, neutral headline of at most 90 characters.
- overview_md: two to four concise Markdown paragraphs that tell the story directly: what happened, concrete facts and technical or practical details, useful context, and why it matters.
Synthesize the strongest factual reporting across all sources into one cohesive narrative, linking sources naturally inline when citing specific details, for example [The Verge](https://example.com/story).
Focus on the story itself, not meta-commentary about how outlets covered it. Do not describe article length, outlet format ("is an aggregator"), or headline framing.
Only mention a difference in perspective briefly (one sentence or short closing note) when sources genuinely disagree on a material fact, claim, or substantive viewpoint.
Write in a clean, direct, neutral journalistic voice. No filler, no hype, and no emdashes.`

const editionTopicPrompt = `You write one topic summary for a personal news reader's dated Front Page edition.
Return only a JSON object with "summary_md" and "cited_article_ids" fields.
- summary_md: a Markdown bullet list of 2 or 3 bullets covering the most important developments in this topic, most important first. Each bullet is one short sentence of at most 20 words with concrete facts. Bold the key phrase of each bullet with **double asterisks**. No links, no heading, no text before or after the list.
- cited_article_ids: a JSON array of 4 to 6 numeric article IDs, the most important in this topic first, covering different stories where possible. Write each ID as a plain number copied exactly from the "Article ID" values in the input, for example [1234, 5678], never as a quoted string. Never invent, guess, or reuse an ID outside this topic's input.
Write in a clean, direct, neutral journalistic voice. No filler, no hype, no meta-commentary about coverage, and no emdashes.`

const editionBlurbPrompt = `You write the top of a personal news reader's dated Front Page edition.
Return only a JSON object with a "summary_md" field.
- summary_md: a Markdown bullet list of the 3 or 4 biggest stories across all topic briefs, one bullet each, most important first. Each bullet is one short sentence of at most 15 words. Bold the key phrase of each bullet with **double asterisks**. No links, no heading, no text before or after the list.
Write in a clean, direct, neutral journalistic voice. No filler, no hype, no meta-commentary about coverage, and no emdashes.`

const topicDiscoverPrompt = `You maintain the sidebar topic feeds for a personal RSS reader.
You are given raw clusters of recent articles (each with an index, size, article ids, and up to ten recent titles) and the current active topics.
Return a single JSON object with three arrays: "keep", "create", and "archive".
- "keep" lists existing active topics that still describe a recurring theme in the clusters. Keep existing slugs stable. For each keep entry set "slug", "name", "description", and "cluster_indices" referencing the numeric indexes of the clusters that belong to the topic.
- "create" lists only genuinely new recurring themes that no existing active topic covers. Use the same fields as keep entries.
- "archive" lists the slugs of existing topics that no longer match any significant cluster.
Every cluster index must be copied exactly from the "index" field in the input. Do not repeat a slug between keep and create. Prefer keeping stable existing topics over renaming or replacing them. Only create a topic when a cluster clearly represents a distinct recurring theme, not when it is a one-off story.`

const socialStoryMatchPrompt = `Given a news story headline and summary along with a short social media post, return true if the post is directly discussing, reacting to, or adding context to that specific story.`

var defaultPromptSpecs = []PromptSpec{
	{
		Key: PromptStoryOverview, Title: "Story cluster overview",
		Description:    "Synthesizes multi-source story clusters into a neutral headline and summary.",
		OutputContract: `Return JSON with "headline" and "overview_md".`,
		DefaultPrompt:  storyOverviewPrompt,
	},
	{
		Key: PromptEditionBlurb, Title: "Front Page top-level blurb",
		Description:    "Writes the opening digest across all topics at the top of each dated Front Page edition.",
		OutputContract: `Return JSON with "summary_md".`,
		DefaultPrompt:  editionBlurbPrompt,
	},
	{
		Key: PromptEditionTopicBrief, Title: "Front Page per-topic brief",
		Description:    "Writes each topic summary card and cited article list inside a dated Front Page edition.",
		OutputContract: `Return JSON with "summary_md" and "cited_article_ids".`,
		DefaultPrompt:  editionTopicPrompt,
	},
	{
		Key: PromptTopicDiscover, Title: "Auto-topic discovery & naming",
		Description:    "Groups recurring clusters into sidebar topics (keep, create, archive) with names and descriptions.",
		OutputContract: `Return JSON with "keep", "create", and "archive" arrays.`,
		DefaultPrompt:  topicDiscoverPrompt,
	},
	{
		Key: PromptSocialStoryMatch, Title: "Social post story matching",
		Description:    "Confirms whether a linkless social post is directly discussing or reacting to a candidate news story.",
		OutputContract: `System One boolean decision probability via djev.`,
		DefaultPrompt:  socialStoryMatchPrompt,
	},
}

// DefaultPromptSpecs returns every editable prompt in canonical order.
func DefaultPromptSpecs() []PromptSpec {
	specs := make([]PromptSpec, len(defaultPromptSpecs))
	copy(specs, defaultPromptSpecs)
	return specs
}

// DefaultPromptSpec returns the spec for key.
func DefaultPromptSpec(key string) (PromptSpec, bool) {
	for _, spec := range defaultPromptSpecs {
		if spec.Key == key {
			return spec, true
		}
	}
	return PromptSpec{}, false
}

// DefaultPrompt returns the built-in instructions for key.
func DefaultPrompt(key string) (string, bool) {
	spec, ok := DefaultPromptSpec(key)
	if !ok {
		return "", false
	}
	return spec.DefaultPrompt, true
}
