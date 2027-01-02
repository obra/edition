package service_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
	"github.com/obra/edition/internal/service"
)

type frontPageFixture struct {
	verge, slashdot, wapo, cnn, standalone int64 // article IDs
	chipCluster, cnnCluster                int64
}

func fpInsert(t *testing.T, d *db.DB, query string, args ...any) int64 {
	t.Helper()
	var id int64
	if err := d.WriteQueryRow(context.Background(), query+" RETURNING id", args...).Scan(&id); err != nil {
		t.Fatalf("insert %q: %v", query, err)
	}
	return id
}

func fpArticle(t *testing.T, d *db.DB, feedID int64, guid, url, title, sourceMeta string, published time.Time) int64 {
	t.Helper()
	return fpInsert(t, d, `INSERT INTO articles (feed_id, guid, url, title, source_meta, published_at) VALUES (?, ?, ?, ?, ?, ?)`,
		feedID, guid, url, title, sourceMeta, db.FormatTime(published))
}

func fpCluster(t *testing.T, d *db.DB, headline, overview string, published time.Time, articleIDs ...int64) int64 {
	t.Helper()
	ts := db.FormatTime(published)
	id := fpInsert(t, d, `INSERT INTO story_clusters (headline, overview_md, first_published_at, last_published_at, article_count) VALUES (?, ?, ?, ?, ?)`,
		headline, overview, ts, ts, len(articleIDs))
	for _, aid := range articleIDs {
		if _, err := d.Exec(context.Background(), `INSERT INTO story_cluster_articles (cluster_id, article_id) VALUES (?, ?)`, id, aid); err != nil {
			t.Fatalf("link cluster article: %v", err)
		}
	}
	return id
}

func fpVoice(t *testing.T, d *db.DB, handle string, clusterID int64, n int, posted time.Time) {
	t.Helper()
	acct := fpInsert(t, d, `INSERT INTO social_accounts (platform, remote_id, handle, is_followed, muted) VALUES ('bluesky', ?, ?, 1, 0)`,
		"did:plc:"+handle, handle)
	post := fpInsert(t, d, `INSERT INTO social_posts (platform, remote_id, author_id, post_url, text, ingest_origin, posted_at) VALUES ('bluesky', ?, ?, ?, 'Worth reading', 'timeline', ?)`,
		fmt.Sprintf("at://%s/post/%d", handle, n), acct, fmt.Sprintf("https://bsky.app/profile/%s/post/%d", handle, n), db.FormatTime(posted))
	if _, err := d.Exec(context.Background(), `INSERT INTO social_post_attachments (social_post_id, cluster_id, match_kind) VALUES (?, ?, 'link')`, post, clusterID); err != nil {
		t.Fatalf("attach voice: %v", err)
	}
}

func seedFrontPage(t *testing.T, d *db.DB) frontPageFixture {
	t.Helper()
	now := time.Now().UTC().Add(-time.Hour)
	verge := fpInsert(t, d, `INSERT INTO feeds (kind, url, title, site_url) VALUES ('rss', 'https://www.theverge.com/rss', 'The Verge', 'https://www.theverge.com')`)
	slash := fpInsert(t, d, `INSERT INTO feeds (kind, url, title) VALUES ('rss', 'https://rss.slashdot.org/Slashdot', 'Slashdot')`)
	bsky := fpInsert(t, d, `INSERT INTO feeds (kind, url, title) VALUES ('social', 'social://bluesky/links', 'Bluesky Links')`)

	var f frontPageFixture
	f.verge = fpArticle(t, d, verge, "v1", "https://www.theverge.com/chip-bill", "Trump refuses to sign tougher AI export control bill", "null", now)
	f.slashdot = fpArticle(t, d, slash, "s1", "https://slashdot.org/chip", "Trump To Let Chip Export Bill Become Law", "null", now.Add(time.Minute))
	f.wapo = fpArticle(t, d, bsky, "b1", "https://www.washingtonpost.com/chip", "Chip bill becomes law", `{"site_name":"Washington Post"}`, now.Add(2*time.Minute))
	f.cnn = fpArticle(t, d, bsky, "b2", "https://cnn.it/abc", "cnn.it/abc", "null", now)
	f.standalone = fpArticle(t, d, verge, "v2", "https://www.theverge.com/echo", "With the Echo Show 16, Amazon finally put a computer in my kitchen", "null", now)

	f.chipCluster = fpCluster(t, d, "Trump lets AI chip export bill become law",
		"President Trump said Sunday he will let the [Export Controls Modernization Act](https://www.theverge.com/chip-bill) become law without signing it. He called it **misguided**.",
		now, f.verge, f.slashdot, f.wapo)
	f.cnnCluster = fpCluster(t, d, "Bomb cyclone slams East Coast", "A nor'easter hit the coast. More follows.", now, f.cnn)

	fpVoice(t, d, "coachfinstock.bsky.social", f.chipCluster, 1, now)
	fpVoice(t, d, "theverge.com", f.chipCluster, 2, now)
	return f
}

func fpSourceNames(sources []model.FrontPageSource) []string {
	names := make([]string, len(sources))
	for i, s := range sources {
		names[i] = s.Name
	}
	return names
}

func fpHandles(voices []model.FrontPageVoice) []string {
	handles := make([]string, len(voices))
	for i, v := range voices {
		handles[i] = v.Handle
	}
	return handles
}

func newFrontPageStream(d *db.DB) *service.StreamService {
	return service.NewStreamService(d).WithSocial(service.NewSocialService(d, nil, nil, false))
}

func TestFrontPageStoriesBuildsTechmemeLines(t *testing.T) {
	d := db.NewTestDB(t)
	ctx := context.Background()
	f := seedFrontPage(t, d)

	stories, err := newFrontPageStream(d).FrontPageStories(ctx, []int64{f.verge, f.slashdot, f.cnn, f.standalone})
	if err != nil {
		t.Fatalf("FrontPageStories: %v", err)
	}
	if len(stories) != 3 {
		t.Fatalf("len(stories) = %d, want 3 (verge and slashdot share a cluster): %+v", len(stories), stories)
	}

	lead := stories[0]
	if lead.Kind != "cluster" || lead.ID != f.chipCluster || lead.Headline != "Trump lets AI chip export bill become law" {
		t.Fatalf("lead = %+v, want the chip cluster", lead)
	}
	if lead.Source != "The Verge" || lead.URL != "https://www.theverge.com/chip-bill" {
		t.Fatalf("lead source/url = %q %q, want The Verge and the cited article URL", lead.Source, lead.URL)
	}
	if got, want := fpSourceNames(lead.MoreSources), []string{"Slashdot", "Washington Post"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("lead more sources = %v, want %v (Verge's own Bluesky account must not repeat the lead)", got, want)
	}
	if got, want := fpHandles(lead.Bluesky), []string{"coachfinstock"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("lead bluesky = %v, want %v", got, want)
	}
	if lead.Bluesky[0].URL != "https://bsky.app/profile/coachfinstock.bsky.social/post/1" {
		t.Fatalf("bluesky url = %q, want the post URL", lead.Bluesky[0].URL)
	}
	if want := "President Trump said Sunday he will let the Export Controls Modernization Act become law without signing it."; lead.Summary != want {
		t.Fatalf("lead summary = %q, want %q", lead.Summary, want)
	}

	if stories[1].Source != "CNN" {
		t.Fatalf("social-feed story source = %q, want CNN (shortlink host mapped to the outlet name; never Bluesky Links)", stories[1].Source)
	}
	if stories[1].Summary != "" {
		t.Fatalf("non-lead summary = %q, want empty", stories[1].Summary)
	}
	if stories[2].Kind != "article" || stories[2].ID != f.standalone || stories[2].Source != "The Verge" {
		t.Fatalf("standalone story = %+v, want an article from The Verge", stories[2])
	}
	if stories[2].MoreSources == nil || stories[2].Bluesky == nil {
		t.Fatalf("empty lists must be non-nil for JSON: %+v", stories[2])
	}
}

func TestFrontPageStoriesSkipsDeletedAndCaps(t *testing.T) {
	d := db.NewTestDB(t)
	ctx := context.Background()
	feed := fpInsert(t, d, `INSERT INTO feeds (kind, url, title) VALUES ('rss', 'https://example.com/rss', 'Example')`)
	ids := []int64{999999}
	for i := 0; i < 8; i++ {
		ids = append(ids, fpArticle(t, d, feed, fmt.Sprintf("g%d", i), fmt.Sprintf("https://example.com/%d", i), fmt.Sprintf("Story %d", i), "null", time.Now().UTC()))
	}

	stream := newFrontPageStream(d)
	stories, err := stream.FrontPageStories(ctx, ids)
	if err != nil {
		t.Fatalf("FrontPageStories with a deleted ID: %v", err)
	}
	if len(stories) != 6 {
		t.Fatalf("len(stories) = %d, want 6 (cap)", len(stories))
	}
	if stories[0].ID != ids[1] {
		t.Fatalf("first story = %d, want %d (missing ID skipped, order kept)", stories[0].ID, ids[1])
	}

	empty, err := stream.FrontPageStories(ctx, nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("FrontPageStories(nil) = %v, %v; want empty non-nil slice", empty, err)
	}
}

type failingStoryLoader struct{}

func (failingStoryLoader) FrontPageStoriesForBriefs(context.Context, [][]int64) ([][]model.FrontPageStory, error) {
	return nil, errors.New("boom")
}

func seedFrontPageEdition(t *testing.T, d *db.DB, cited []int64) int64 {
	t.Helper()
	now := db.FormatTime(time.Now().UTC())
	edition := fpInsert(t, d, `INSERT INTO editions (title, period_start, period_end, summary_md, summary_html) VALUES ('Morning', ?, ?, '- Top', '<ul><li>Top</li></ul>')`, now, now)
	fpInsert(t, d, `INSERT INTO edition_topic_briefs (edition_id, topic_name, topic_slug, summary_md, summary_html, cited_article_ids, story_count) VALUES (?, 'US Politics', 'us-politics', '- Bullet', '<ul><li>Bullet</li></ul>', ?, 8)`,
		edition, db.JSONInt64s(cited))
	return edition
}

func TestEditionBriefsCarryStories(t *testing.T) {
	d := db.NewTestDB(t)
	ctx := context.Background()
	f := seedFrontPage(t, d)
	editionID := seedFrontPageEdition(t, d, []int64{f.verge})

	eds := service.NewEditionService(d, nil, true).WithStories(newFrontPageStream(d))
	got, err := eds.GetEdition(ctx, editionID)
	if err != nil {
		t.Fatalf("GetEdition: %v", err)
	}
	stories := got.TopicBriefs[0].Stories
	if len(stories) != 1 || stories[0].Source != "The Verge" {
		t.Fatalf("brief stories = %+v, want one story from The Verge", stories)
	}
}

func TestEditionBriefsSurviveStoryLoaderError(t *testing.T) {
	d := db.NewTestDB(t)
	ctx := context.Background()
	f := seedFrontPage(t, d)
	editionID := seedFrontPageEdition(t, d, []int64{f.verge})

	got, err := service.NewEditionService(d, nil, true).WithStories(failingStoryLoader{}).GetEdition(ctx, editionID)
	if err != nil {
		t.Fatalf("GetEdition with a failing story loader: %v", err)
	}
	brief := got.TopicBriefs[0]
	if brief.SummaryHTML != "<ul><li>Bullet</li></ul>" {
		t.Fatalf("brief summary = %q, want it intact", brief.SummaryHTML)
	}
	if brief.Stories == nil || len(brief.Stories) != 0 {
		t.Fatalf("brief stories = %#v, want empty non-nil", brief.Stories)
	}

	plain, err := service.NewEditionService(d, nil, true).GetEdition(ctx, editionID)
	if err != nil || plain.TopicBriefs[0].Stories == nil {
		t.Fatalf("without a loader: stories = %#v, err = %v; want empty non-nil", plain.TopicBriefs[0].Stories, err)
	}
}

func TestFrontPageStoriesTreatsNewsAccountsAsOutlets(t *testing.T) {
	d := db.NewTestDB(t)
	ctx := context.Background()
	f := seedFrontPage(t, d)
	// An unrelated article proves npr.org is a publication Edition has seen.
	bsky := fpInsert(t, d, `INSERT INTO feeds (kind, url, title) VALUES ('social', 'social://bluesky/links2', 'More Bluesky Links')`)
	fpArticle(t, d, bsky, "n1", "https://n.pr/xyz", "NPR story", `{"site_name":"NPR","domain":"npr.org"}`, time.Now().UTC())
	now := time.Now().UTC()
	fpVoice(t, d, "cnn.com", f.cnnCluster, 10, now)
	fpVoice(t, d, "npr.org", f.cnnCluster, 11, now)
	fpVoice(t, d, "corybooker.com", f.cnnCluster, 12, now)

	stories, err := newFrontPageStream(d).FrontPageStories(ctx, []int64{f.cnn})
	if err != nil {
		t.Fatalf("FrontPageStories: %v", err)
	}
	story := stories[0]
	if story.Source != "CNN" {
		t.Fatalf("source = %q, want CNN", story.Source)
	}
	if got, want := fpSourceNames(story.MoreSources), []string{"NPR"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("more sources = %v, want %v (@cnn.com is the lead outlet, @npr.org a known publication)", got, want)
	}
	if got, want := fpHandles(story.Bluesky), []string{"corybooker.com"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("bluesky = %v, want %v (a person with a custom-domain handle stays a person)", got, want)
	}
}

func TestFrontPageStoriesNamesOutletsNotSectionsOrShortlinks(t *testing.T) {
	d := db.NewTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Add(-time.Hour)
	geekwire := fpInsert(t, d, `INSERT INTO feeds (kind, url, title, site_url) VALUES ('rss', 'https://www.geekwire.com/feed/', 'GeekWire', 'https://www.geekwire.com/')`)
	// The NYT feed is a section feed whose title names the section, not the outlet.
	fpInsert(t, d, `INSERT INTO feeds (kind, url, title, site_url) VALUES ('rss', 'https://rss.nytimes.com/tech.xml', 'Technology', 'https://www.nytimes.com/section/technology')`)
	bsky := fpInsert(t, d, `INSERT INTO feeds (kind, url, title) VALUES ('social', 'social://bluesky/links', 'Bluesky Links')`)
	lead := fpArticle(t, d, geekwire, "g1", "https://www.geekwire.com/2026/gates-10b", "Gates channels $10B into new nonprofit", "null", now)
	nyt := fpArticle(t, d, bsky, "b1", "https://nytimes.visitlink.me/hn7uJi", "Bill Gates Has Donated at Least $10 Billion",
		`{"site_name":"nytimes.visitlink.me","domain":"nytimes.visitlink.me"}`, now.Add(time.Minute))
	cluster := fpCluster(t, d, "Gates channels $10B into new nonprofit", "Bill Gates gave $10 billion to a new nonprofit. More.", now, lead, nyt)
	fpVoice(t, d, "nytimes.com", cluster, 1, now)

	stories, err := newFrontPageStream(d).FrontPageStories(ctx, []int64{lead})
	if err != nil {
		t.Fatalf("FrontPageStories: %v", err)
	}
	if got := stories[0].Source; got != "GeekWire" {
		t.Fatalf("source = %q, want GeekWire", got)
	}
	if got, want := fpSourceNames(stories[0].MoreSources), []string{"New York Times"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("more sources = %v, want %v (visitlink shortlink and @nytimes.com are both the NYT, not \"Technology\")", got, want)
	}
}

func TestFrontPageStoriesPassesRelayAccountsThroughToTheirLinks(t *testing.T) {
	d := db.NewTestDB(t)
	ctx := context.Background()
	f := seedFrontPage(t, d)
	// relay.example is a link-relay account: a known domain whose posts share
	// other outlets' links.
	site := fpInsert(t, d, `INSERT INTO feeds (kind, url, title) VALUES ('social', 'social://bluesky/links2', 'More Bluesky Links')`)
	fpArticle(t, d, site, "t1", "https://relay.example/about", "About Relay", "null", time.Now().UTC())
	acct := fpInsert(t, d, `INSERT INTO social_accounts (platform, remote_id, handle, is_followed, muted) VALUES ('bluesky', 'did:plc:relay', 'relay.example', 1, 0)`)
	relay := func(n int, clusterID int64, link string) {
		post := fpInsert(t, d, `INSERT INTO social_posts (platform, remote_id, author_id, post_url, text, ingest_origin, posted_at) VALUES ('bluesky', ?, ?, ?, ?, 'timeline', ?)`,
			fmt.Sprintf("at://relay/post/%d", n), acct, fmt.Sprintf("https://bsky.app/profile/relay.example/post/%d", n),
			"Headline (via @someone.bsky.social) "+link, db.FormatTime(time.Now().UTC()))
		if _, err := d.Exec(ctx, `INSERT INTO social_post_attachments (social_post_id, cluster_id, canonical_url, match_kind) VALUES (?, ?, ?, 'link')`, post, clusterID, link); err != nil {
			t.Fatalf("attach relay: %v", err)
		}
	}
	relay(1, f.cnnCluster, "https://news.sulat.com/2026/12/31/storm")
	relay(2, f.chipCluster, "https://www.theverge.com/chip-bill")

	stories, err := newFrontPageStream(d).FrontPageStories(ctx, []int64{f.cnn, f.verge})
	if err != nil {
		t.Fatalf("FrontPageStories: %v", err)
	}
	cnn := stories[0]
	if got, want := fpSourceNames(cnn.MoreSources), []string{"news.sulat.com"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("cnn more = %v, want %v (relay passes through to the outlet it links)", got, want)
	}
	if got := cnn.MoreSources[0].URL; got != "https://news.sulat.com/2026/12/31/storm" {
		t.Fatalf("relay outlet url = %q, want the linked article", got)
	}
	chip := stories[1]
	if got, want := fpSourceNames(chip.MoreSources), []string{"Slashdot", "Washington Post"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("chip more = %v, want %v (a relay of an already-listed outlet adds nothing)", got, want)
	}
	for _, st := range stories {
		if len(st.Bluesky) > 0 && st.Bluesky[0].Handle == "relay.example" {
			t.Fatalf("relay account listed as a person: %+v", st.Bluesky)
		}
	}
}

func TestFrontPageStoriesForBriefsBatchesPerBrief(t *testing.T) {
	d := db.NewTestDB(t)
	ctx := context.Background()
	f := seedFrontPage(t, d)

	got, err := newFrontPageStream(d).FrontPageStoriesForBriefs(ctx, [][]int64{{f.verge}, {}, {f.cnn, 999999}, {f.slashdot}})
	if err != nil {
		t.Fatalf("FrontPageStoriesForBriefs: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("len = %d, want one result per brief", len(got))
	}
	if len(got[0]) != 1 || got[0][0].Source != "The Verge" || got[0][0].Summary == "" {
		t.Fatalf("brief 0 = %+v, want the chip cluster led by The Verge with a summary", got[0])
	}
	if got[1] == nil || len(got[1]) != 0 {
		t.Fatalf("brief 1 = %#v, want empty non-nil", got[1])
	}
	if len(got[2]) != 1 || got[2][0].ID != f.cnnCluster {
		t.Fatalf("brief 2 = %+v, want the cnn cluster", got[2])
	}
	// The same cluster may lead two topics; each brief gets its own lead copy.
	if len(got[3]) != 1 || got[3][0].ID != f.chipCluster || got[3][0].Source != "Slashdot" || got[3][0].Summary == "" {
		t.Fatalf("brief 3 = %+v, want the chip cluster led by Slashdot with a summary", got[3])
	}
}
