package service

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
)

// Front Page story lines: a Techmeme-style list built from a topic brief's
// cited articles.
const (
	frontPageMaxStories   = 6
	frontPageMaxVoices    = 8
	frontPageSummaryRunes = 220
)

type frontPageArticle struct {
	id, clusterID int64
	name          string // publication name shown to the reader
	url           string
	title         string
	published     time.Time
}

const frontPageArticleSQL = `SELECT a.id, COALESCE(sca.cluster_id, 0), ` + feedTitleColumn + `, f.title, f.kind, a.url, a.title, a.published_at
FROM articles a
JOIN feeds f ON f.id = a.feed_id
LEFT JOIN story_cluster_articles sca ON sca.article_id = a.id
WHERE `

// FrontPageStories builds the story lines for one brief; see
// FrontPageStoriesForBriefs.
func (s *StreamService) FrontPageStories(ctx context.Context, citedIDs []int64) ([]model.FrontPageStory, error) {
	all, err := s.FrontPageStoriesForBriefs(ctx, [][]int64{citedIDs})
	if err != nil {
		return nil, err
	}
	return all[0], nil
}

// FrontPageStoriesForBriefs turns each brief's cited article IDs (most
// important first) into at most frontPageMaxStories story lines, loading the
// whole edition in one batch of queries. Articles sharing a story cluster
// collapse into one line; IDs whose article no longer exists are skipped.
// Only each brief's first story carries a summary and an image.
func (s *StreamService) FrontPageStoriesForBriefs(ctx context.Context, briefs [][]int64) ([][]model.FrontPageStory, error) {
	result := make([][]model.FrontPageStory, len(briefs))
	for i := range result {
		result[i] = make([]model.FrontPageStory, 0)
	}
	var allIDs []int64
	for _, ids := range briefs {
		allIDs = append(allIDs, ids...)
	}
	if len(allIDs) == 0 {
		return result, nil
	}

	cited, err := s.frontPageArticles(ctx, `a.id IN (SELECT value FROM json_each(?))`, db.JSONInt64s(allIDs))
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]frontPageArticle, len(cited))
	for _, a := range cited {
		byID[a.id] = a
	}

	picks := make([][]frontPageArticle, len(briefs))
	var clusterIDs []int64
	clusterSeen := make(map[int64]bool)
	for b, ids := range briefs {
		seenCluster := make(map[int64]bool)
		seenArticle := make(map[int64]bool)
		for _, id := range ids {
			a, ok := byID[id]
			if !ok || seenArticle[id] {
				continue
			}
			seenArticle[id] = true
			if a.clusterID != 0 {
				if seenCluster[a.clusterID] {
					continue
				}
				seenCluster[a.clusterID] = true
				if !clusterSeen[a.clusterID] {
					clusterSeen[a.clusterID] = true
					clusterIDs = append(clusterIDs, a.clusterID)
				}
			}
			picks[b] = append(picks[b], a)
			if len(picks[b]) == frontPageMaxStories {
				break
			}
		}
	}

	members := make(map[int64][]frontPageArticle)
	headlines := make(map[int64]string)
	overviews := make(map[int64]string)
	if len(clusterIDs) > 0 {
		rows, err := s.frontPageArticles(ctx, `sca.cluster_id IN (SELECT value FROM json_each(?)) ORDER BY a.published_at ASC, a.id ASC`, db.JSONInt64s(clusterIDs))
		if err != nil {
			return nil, err
		}
		for _, m := range rows {
			members[m.clusterID] = append(members[m.clusterID], m)
		}
		if err := s.frontPageClusterText(ctx, clusterIDs, headlines, overviews); err != nil {
			return nil, err
		}
	}

	type slot struct{ brief, story int }
	var items []model.StreamItem
	var slots []slot
	var leadItems []model.StreamItem
	var leadBriefs []int
	for b, briefPicks := range picks {
		for i, p := range briefPicks {
			story, item := frontPageStory(p, members, headlines)
			if i == 0 && p.clusterID != 0 {
				story.Summary = frontPageSummary(overviews[p.clusterID])
			}
			result[b] = append(result[b], story)
			items = append(items, item)
			slots = append(slots, slot{b, i})
			if i == 0 {
				leadItems = append(leadItems, item)
				leadBriefs = append(leadBriefs, b)
			}
		}
	}
	if len(items) == 0 {
		return result, nil
	}

	if s.social != nil {
		feedNames, err := s.frontPageFeedHosts(ctx)
		if err != nil {
			return nil, err
		}
		if err := s.social.LoadVoicesForStreamItems(ctx, items); err != nil {
			return nil, err
		}
		known, err := s.frontPageKnownHosts(ctx)
		if err != nil {
			return nil, err
		}
		links, err := s.frontPageVoiceLinks(ctx, items)
		if err != nil {
			return nil, err
		}
		for k, sl := range slots {
			p := picks[sl.brief][sl.story]
			s.addFrontPageVoices(&result[sl.brief][sl.story], items[k].Voices, frontPageStoryHosts(p, members), feedNames, known, links)
		}
	}

	if err := s.hydrateLeadImages(ctx, leadItems); err != nil {
		return nil, err
	}
	for k, b := range leadBriefs {
		result[b][0].ImageURL = leadItems[k].ImageURL
	}
	return result, nil
}

// frontPageStory builds one story line (without voices, summary or image) and
// the stream item used to load its voices and lead image.
func frontPageStory(p frontPageArticle, members map[int64][]frontPageArticle, headlines map[int64]string) (model.FrontPageStory, model.StreamItem) {
	story := model.FrontPageStory{
		Kind:        "article",
		ID:          p.id,
		Headline:    p.title,
		URL:         p.url,
		Source:      p.name,
		MoreSources: make([]model.FrontPageSource, 0),
		Bluesky:     make([]model.FrontPageVoice, 0),
	}
	item := model.StreamItem{Kind: "article", ID: p.id}
	if p.clusterID == 0 {
		return story, item
	}
	story.Kind, story.ID = "cluster", p.clusterID
	if h := strings.TrimSpace(headlines[p.clusterID]); h != "" {
		story.Headline = h
	}
	listed := map[string]bool{story.Source: true}
	for _, m := range members[p.clusterID] {
		if m.id == p.id || listed[m.name] {
			continue
		}
		listed[m.name] = true
		story.MoreSources = append(story.MoreSources, model.FrontPageSource{Name: m.name, URL: m.url})
	}
	item = model.StreamItem{Kind: "cluster", ID: p.clusterID}
	for _, m := range members[p.clusterID] {
		item.Articles = append(item.Articles, model.Article{ID: m.id})
	}
	return story, item
}

func (s *StreamService) frontPageArticles(ctx context.Context, where string, arg any) ([]frontPageArticle, error) {
	rows, err := s.db.Query(ctx, frontPageArticleSQL+where, arg)
	if err != nil {
		return nil, fmt.Errorf("query front page articles: %w", err)
	}
	defer rows.Close()
	var out []frontPageArticle
	for rows.Next() {
		var a frontPageArticle
		var label, feedTitle, feedKind string
		if err := rows.Scan(&a.id, &a.clusterID, &label, &feedTitle, &feedKind, &a.url, &a.title, db.ScanTime(&a.published)); err != nil {
			return nil, fmt.Errorf("scan front page article: %w", err)
		}
		a.name = publicationName(label, feedTitle, feedKind, a.url)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate front page articles: %w", err)
	}
	return out, nil
}

func (s *StreamService) frontPageClusterText(ctx context.Context, ids []int64, headlines, overviews map[int64]string) error {
	rows, err := s.db.Query(ctx, `SELECT id, headline, COALESCE(overview_md, '') FROM story_clusters WHERE id IN (SELECT value FROM json_each(?))`, db.JSONInt64s(ids))
	if err != nil {
		return fmt.Errorf("query front page clusters: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var headline, overview string
		if err := rows.Scan(&id, &headline, &overview); err != nil {
			return fmt.Errorf("scan front page cluster: %w", err)
		}
		headlines[id], overviews[id] = headline, overview
	}
	return rows.Err()
}

// frontPageFeedHosts maps each subscribed feed's site and feed host to its title,
// so a Bluesky account named after a publication's domain can be recognised.
func (s *StreamService) frontPageFeedHosts(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.Query(ctx, `SELECT title, url, COALESCE(site_url, '') FROM feeds WHERE kind NOT IN ('social', 'manual')`)
	if err != nil {
		return nil, fmt.Errorf("query front page feed hosts: %w", err)
	}
	defer rows.Close()
	names := make(map[string]string)
	for rows.Next() {
		var title, feedURL, siteURL string
		if err := rows.Scan(&title, &feedURL, &siteURL); err != nil {
			return nil, fmt.Errorf("scan front page feed host: %w", err)
		}
		for _, u := range []string{siteURL, feedURL} {
			if h := hostOf(u); h != "" {
				if _, ok := names[h]; !ok {
					names[h] = title
				}
			}
		}
	}
	return names, rows.Err()
}

// frontPageKnownHosts is every publication domain Edition holds an article
// from, plus the outlets behind known shortlinks. A Bluesky account named
// after one of these domains is a news outlet, not a person.
func (s *StreamService) frontPageKnownHosts(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.Query(ctx, `SELECT url FROM articles`)
	if err != nil {
		return nil, fmt.Errorf("query front page known hosts: %w", err)
	}
	defer rows.Close()
	known := make(map[string]bool)
	for domain := range frontPageOutletNames {
		known[domain] = true
	}
	for _, domain := range frontPageShortlinks {
		if domain != "" {
			known[domain] = true
		}
	}
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return nil, fmt.Errorf("scan front page known host: %w", err)
		}
		if h := publicationHost(u); h != "" {
			known[h] = true
		}
	}
	return known, rows.Err()
}

// frontPageStoryHosts maps the hosts of a story's own articles to their
// publication names.
func frontPageStoryHosts(pick frontPageArticle, members map[int64][]frontPageArticle) map[string]string {
	hosts := map[string]string{}
	articles := []frontPageArticle{pick}
	if pick.clusterID != 0 {
		articles = members[pick.clusterID]
	}
	for _, a := range articles {
		if h := publicationHost(a.url); h != "" {
			hosts[h] = a.name
		}
	}
	return hosts
}

// frontPageVoiceLinks maps each voice's post URL to the first URL the post
// links to, so outlet accounts that relay other sites' links (news aggregator accounts)
// can pass through to the site they shared.
func (s *StreamService) frontPageVoiceLinks(ctx context.Context, items []model.StreamItem) (map[string]string, error) {
	var postURLs []string
	for _, item := range items {
		if item.Voices == nil {
			continue
		}
		for _, v := range item.Voices.InlineVoices {
			postURLs = append(postURLs, v.PostURL)
		}
		for _, v := range item.Voices.AlsoVoices {
			postURLs = append(postURLs, v.PostURL)
		}
	}
	links := make(map[string]string)
	if len(postURLs) == 0 {
		return links, nil
	}
	rows, err := s.db.Query(ctx, `SELECT p.post_url, COALESCE(NULLIF(x.canonical_url, ''), a.url, '')
FROM social_posts p
JOIN social_post_attachments x ON x.social_post_id = p.id AND x.match_kind IN ('link', 'quote_link')
LEFT JOIN articles a ON a.id = x.article_id
WHERE p.post_url IN (SELECT value FROM json_each(?))
ORDER BY x.id`, db.JSONStrings(postURLs))
	if err != nil {
		return nil, fmt.Errorf("query front page voice links: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var postURL, link string
		if err := rows.Scan(&postURL, &link); err != nil {
			return nil, fmt.Errorf("scan front page voice link: %w", err)
		}
		if _, ok := links[postURL]; !ok && link != "" {
			links[postURL] = link
		}
	}
	return links, rows.Err()
}

// addFrontPageVoices splits a story's Bluesky voices: accounts named after a
// publication's domain join "More:", people go on the "Bluesky:" line. An
// outlet account whose post links to a different site is a relay, so the
// site it linked is listed instead (and dropped if already listed).
func (s *StreamService) addFrontPageVoices(story *model.FrontPageStory, voices *model.StoryVoicesSummary, storyHosts, feedNames map[string]string, known map[string]bool, links map[string]string) {
	if voices == nil {
		return
	}
	type voice struct{ handle, postURL, profileURL string }
	var all []voice
	for _, v := range voices.InlineVoices {
		all = append(all, voice{v.Handle, v.PostURL, v.ProfileURL})
	}
	for _, v := range voices.AlsoVoices {
		all = append(all, voice{v.Handle, v.PostURL, v.ProfileURL})
	}

	listed := map[string]bool{story.Source: true}
	for _, src := range story.MoreSources {
		listed[src.Name] = true
	}
	seen := map[string]bool{}
	for _, v := range all {
		handle := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(v.handle), "@"))
		if handle == "" || seen[handle] {
			continue
		}
		seen[handle] = true
		link := v.postURL
		if link == "" {
			link = v.profileURL
		}
		_, isStoryHost := storyHosts[handle]
		_, isFeedHost := feedNames[handle]
		if isStoryHost || isFeedHost || known[handle] {
			if shared := links[v.postURL]; shared != "" {
				if host := publicationHost(shared); host != "" && host != handle {
					name := outletName(host)
					if name == "" {
						name = host
					}
					s.addFrontPageOutlet(story, listed, name, shared)
					continue
				}
			}
		}
		if name, ok := storyHosts[handle]; ok {
			s.addFrontPageOutlet(story, listed, name, link)
			continue
		}
		if name, ok := feedNames[handle]; ok {
			if known := outletName(handle); known != "" {
				name = known
			}
			s.addFrontPageOutlet(story, listed, name, link)
			continue
		}
		if known[handle] {
			name := outletName(handle)
			if name == "" {
				name = handle
			}
			s.addFrontPageOutlet(story, listed, name, link)
			continue
		}
		if len(story.Bluesky) < frontPageMaxVoices {
			story.Bluesky = append(story.Bluesky, model.FrontPageVoice{Handle: strings.TrimSuffix(handle, ".bsky.social"), URL: link})
		}
	}
}

func (s *StreamService) addFrontPageOutlet(story *model.FrontPageStory, listed map[string]bool, name, link string) {
	if listed[name] {
		return
	}
	listed[name] = true
	story.MoreSources = append(story.MoreSources, model.FrontPageSource{Name: name, URL: link})
}

// publicationName returns the outlet name for an article: a known outlet's
// name first (feed titles often name a section, such as "Technology"). Social link feeds
// (and saved pages) fall back to the article's host instead of the feed's own
// title, so "Bluesky Links" is never shown as a source.
func publicationName(label, feedTitle, feedKind, articleURL string) string {
	if name := outletName(publicationHost(articleURL)); name != "" {
		return name
	}
	fallback := (feedKind == "social" && label == feedTitle) || (feedKind == "manual" && label == "Saved")
	if fallback || strings.TrimSpace(label) == "" {
		if h := publicationHost(articleURL); h != "" {
			return h
		}
	}
	return label
}

// frontPageShortlinks maps news outlets' link-shortener hosts (common in
// Bluesky posts) to the outlet's own domain.
var frontPageShortlinks = map[string]string{
	"cnn.it": "cnn.com", "n.pr": "npr.org", "nyti.ms": "nytimes.com", "wapo.st": "washingtonpost.com",
	"bbc.in": "bbc.co.uk", "reut.rs": "reuters.com", "apne.ws": "apnews.com", "politi.co": "politico.com",
	"bloom.bg": "bloomberg.com", "on.wsj.com": "wsj.com", "nbcnews.to": "nbcnews.com", "abcn.ws": "abcnews.go.com",
	"cbsn.ws": "cbsnews.com", "econ.st": "economist.com", "ti.me": "time.com", "theatln.tc": "theatlantic.com",
	"wrd.cm": "wired.com", "engt.co": "engadget.com", "tcrn.ch": "techcrunch.com",
	"lat.ms": "latimes.com", "gu.com": "theguardian.com", "ab.co": "abc.net.au", "axios.link": "axios.com",
	"interc.pt": "theintercept.com",
	// Branded visitlink.me shortlinks used by outlets on Bluesky.
	"nytimes.visitlink.me": "nytimes.com", "the-verge.visitlink.me": "theverge.com", "vulture.visitlink.me": "vulture.com",
	"gothamist.visitlink.me": "gothamist.com", "on-the-media.visitlink.me": "wnycstudios.org",
}

// publicationHost is hostOf with outlet shortlinks resolved to the outlet's
// domain ("https://cnn.it/x" -> "cnn.com").
func publicationHost(raw string) string {
	h := hostOf(raw)
	if domain, ok := frontPageShortlinks[h]; ok && domain != "" {
		return domain
	}
	return h
}

func hostOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

var (
	frontPageMDLink  = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	frontPageMDMarks = strings.NewReplacer("**", "", "__", "", "*", "", "`", "")
	frontPageAbbrevs = frontPageAbbrevSet("mr mrs ms dr st jr sr vs inc co corp ltd dept univ no mt ft " +
		"sen sens rep reps gov govs lt gen col sgt capt cmdr adm maj prof rev hon atty supt pres " +
		"jan feb mar apr aug sep sept oct nov dec approx est etc")
	frontPageSpaceRun = regexp.MustCompile(`\s+`)
)

// frontPageSummary returns the first sentence of a story overview as plain
// text, at most frontPageSummaryRunes runes.
func frontPageSummary(overviewMD string) string {
	para, _, _ := strings.Cut(strings.TrimSpace(overviewMD), "\n\n")
	text := frontPageMDLink.ReplaceAllString(para, "$1")
	text = frontPageMDMarks.Replace(text)
	text = strings.TrimSpace(frontPageSpaceRun.ReplaceAllString(text, " "))
	if text == "" {
		return ""
	}
	sentence := text
	runes := []rune(text)
	for i, r := range runes {
		if r != '.' && r != '!' && r != '?' {
			continue
		}
		if i+2 >= len(runes) || runes[i+1] != ' ' {
			continue
		}
		next := runes[i+2]
		if !unicode.IsUpper(next) && next != '"' && next != '“' && next != '\'' {
			continue
		}
		start := i
		for start > 0 && runes[start-1] != ' ' {
			start--
		}
		word := string(runes[start : i+1])
		if r == '.' && frontPageIsAbbrev(word) {
			continue
		}
		if i+1 < frontPageMinSentenceRunes {
			continue
		}
		sentence = string(runes[:i+1])
		break
	}
	if utf8.RuneCountInString(sentence) > frontPageSummaryRunes {
		cut := []rune(sentence)[:frontPageSummaryRunes-1]
		sentence = strings.TrimRight(string(cut), " ,;:") + "…"
	}
	return sentence
}

// frontPageMinSentenceRunes keeps a summary from stopping at a stub such as
// "It rained."; shorter openers run on to the next sentence end.
const frontPageMinSentenceRunes = 25

func frontPageAbbrevSet(words string) map[string]bool {
	set := make(map[string]bool)
	for _, w := range strings.Fields(words) {
		set[w+"."] = true
	}
	return set
}

func frontPageIsAbbrev(word string) bool {
	w := strings.ToLower(strings.TrimLeft(word, "(\"“'"))
	if frontPageAbbrevs[w] {
		return true
	}
	// Initials and dotted abbreviations: "U.S.", "J.", "a.m."
	core := strings.TrimSuffix(w, ".")
	return utf8.RuneCountInString(core) <= 1 || strings.Contains(core, ".")
}
