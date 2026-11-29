package feeds

import (
	"bytes"
	"context"
	"encoding/xml"
	"strings"
	"testing"

	"github.com/obra/edition/internal/db"
)

// opmlTestDocument is a nested OPML 2.0 subscription list with two categories
// and one uncategorized feed.
const opmlTestDocument = `<?xml version="1.0" encoding="UTF-8"?>
<opml version="2.0">
  <head><title>Test subscriptions</title></head>
  <body>
    <outline text="Tech" title="Tech">
      <outline text="The Go Blog" title="The Go Blog" type="rss" xmlUrl="https://blog.golang.org/feed.atom" htmlUrl="https://blog.golang.org/"/>
      <outline text="LWN" title="LWN" type="rss" xmlUrl="https://lwn.net/headlines/rss" htmlUrl="https://lwn.net/"/>
    </outline>
    <outline text="Photography" title="Photography">
      <outline text="PetaPixel" title="PetaPixel" type="rss" xmlUrl="https://petapixel.com/feed/" htmlUrl="https://petapixel.com/"/>
    </outline>
    <outline text="Loose Feed" title="Loose Feed" type="rss" xmlUrl="https://example.com/feed.xml"/>
  </body>
</opml>`

// opmlTestOutline mirrors one OPML outline for unmarshaling exported documents.
type opmlTestOutline struct {
	Text     string            `xml:"text,attr"`
	Title    string            `xml:"title,attr"`
	Type     string            `xml:"type,attr"`
	XMLURL   string            `xml:"xmlUrl,attr"`
	HTMLURL  string            `xml:"htmlUrl,attr"`
	Outlines []opmlTestOutline `xml:"outline"`
}

// opmlTestExported mirrors an exported OPML 2.0 document.
type opmlTestExported struct {
	XMLName xml.Name `xml:"opml"`
	Version string   `xml:"version,attr"`
	Head    struct {
		Title string `xml:"title"`
	} `xml:"head"`
	Body struct {
		Outlines []opmlTestOutline `xml:"outline"`
	} `xml:"body"`
}

// opmlTestFeedRow is one feeds row joined to its category name.
type opmlTestFeedRow struct {
	title    string
	siteURL  string
	category string
}

// opmlTestLoadFeeds reads every feed with its category name, keyed by URL.
func opmlTestLoadFeeds(t *testing.T, pool db.DB) map[string]opmlTestFeedRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT f.url, f.title, COALESCE(f.site_url, ''), COALESCE(c.name, '')
		FROM feeds f
		LEFT JOIN categories c ON c.id = f.category_id`)
	if err != nil {
		t.Fatalf("query feeds: %v", err)
	}
	defer rows.Close()

	feeds := make(map[string]opmlTestFeedRow)
	for rows.Next() {
		var url string
		var row opmlTestFeedRow
		if err := rows.Scan(&url, &row.title, &row.siteURL, &row.category); err != nil {
			t.Fatalf("scan feed: %v", err)
		}
		feeds[url] = row
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate feeds: %v", err)
	}
	return feeds
}

// opmlTestRowCount returns the number of rows in a table.
func opmlTestRowCount(t *testing.T, pool db.DB, table string) int {
	t.Helper()
	if table != "feeds" && table != "categories" {
		t.Fatalf("opmlTestRowCount: unsupported table %q", table)
	}
	var count int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&count); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

// opmlTestFeedOutlines flattens the feed outlines (those with an xmlUrl).
func opmlTestFeedOutlines(outlines []opmlTestOutline) []opmlTestOutline {
	var feeds []opmlTestOutline
	for _, outline := range outlines {
		if outline.XMLURL != "" {
			feeds = append(feeds, outline)
			continue
		}
		feeds = append(feeds, opmlTestFeedOutlines(outline.Outlines)...)
	}
	return feeds
}

// opmlTestCategoryNames returns the names of container outlines in document order.
func opmlTestCategoryNames(outlines []opmlTestOutline) []string {
	names := []string{}
	for _, outline := range outlines {
		if outline.XMLURL == "" && len(outline.Outlines) > 0 {
			names = append(names, outline.Text)
		}
	}
	return names
}

// opmlTestSet converts a slice of strings to a membership set.
func opmlTestSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		set[value] = true
	}
	return set
}

func TestOPMLRoundTripWithCategories(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	svc := NewOPMLService(pool)

	imported, err := svc.ImportOPML(ctx, strings.NewReader(opmlTestDocument))
	if err != nil {
		t.Fatalf("ImportOPML: %v", err)
	}
	if imported != 4 {
		t.Fatalf("ImportOPML returned %d, want 4", imported)
	}
	if got := opmlTestRowCount(t, pool, "feeds"); got != 4 {
		t.Fatalf("feeds rows = %d, want 4", got)
	}
	if got := opmlTestRowCount(t, pool, "categories"); got != 2 {
		t.Fatalf("categories rows = %d, want 2", got)
	}

	wantFeeds := map[string]opmlTestFeedRow{
		"https://blog.golang.org/feed.atom": {
			title: "The Go Blog", siteURL: "https://blog.golang.org/", category: "Tech",
		},
		"https://lwn.net/headlines/rss": {
			title: "LWN", siteURL: "https://lwn.net/", category: "Tech",
		},
		"https://petapixel.com/feed/": {
			title: "PetaPixel", siteURL: "https://petapixel.com/", category: "Photography",
		},
		"https://example.com/feed.xml": {
			title: "Loose Feed", siteURL: "", category: "",
		},
	}
	feeds := opmlTestLoadFeeds(t, pool)
	if len(feeds) != len(wantFeeds) {
		t.Fatalf("loaded %d feeds, want %d", len(feeds), len(wantFeeds))
	}
	for url, want := range wantFeeds {
		got, ok := feeds[url]
		if !ok {
			t.Errorf("feed %q missing", url)
			continue
		}
		if got.title != want.title {
			t.Errorf("%s title = %q, want %q", url, got.title, want.title)
		}
		if got.siteURL != want.siteURL {
			t.Errorf("%s site_url = %q, want %q", url, got.siteURL, want.siteURL)
		}
		if got.category != want.category {
			t.Errorf("%s category = %q, want %q", url, got.category, want.category)
		}
	}

	reimported, err := svc.ImportOPML(ctx, strings.NewReader(opmlTestDocument))
	if err != nil {
		t.Fatalf("second ImportOPML: %v", err)
	}
	if reimported != 0 {
		t.Errorf("second ImportOPML returned %d, want 0", reimported)
	}
	if got := opmlTestRowCount(t, pool, "feeds"); got != 4 {
		t.Errorf("feeds rows after re-import = %d, want 4", got)
	}
	if got := opmlTestRowCount(t, pool, "categories"); got != 2 {
		t.Errorf("categories rows after re-import = %d, want 2", got)
	}

	var buf bytes.Buffer
	if err := svc.ExportOPML(ctx, &buf); err != nil {
		t.Fatalf("ExportOPML: %v", err)
	}

	var exported opmlTestExported
	if err := xml.Unmarshal(buf.Bytes(), &exported); err != nil {
		t.Fatalf("unmarshal exported OPML: %v\n%s", err, buf.String())
	}
	if exported.Version != "2.0" {
		t.Errorf("opml version = %q, want %q", exported.Version, "2.0")
	}
	if exported.Head.Title != "Edition subscriptions" {
		t.Errorf("head title = %q, want %q", exported.Head.Title, "Edition subscriptions")
	}

	feedOutlines := opmlTestFeedOutlines(exported.Body.Outlines)
	if len(feedOutlines) != 4 {
		t.Fatalf("exported %d feed outlines, want 4\n%s", len(feedOutlines), buf.String())
	}
	gotURLs := make([]string, 0, len(feedOutlines))
	for _, outline := range feedOutlines {
		gotURLs = append(gotURLs, outline.XMLURL)
		if outline.Type != "rss" {
			t.Errorf("feed outline %q type = %q, want %q", outline.XMLURL, outline.Type, "rss")
		}
	}
	wantURLs := opmlTestSet([]string{
		"https://blog.golang.org/feed.atom",
		"https://lwn.net/headlines/rss",
		"https://petapixel.com/feed/",
		"https://example.com/feed.xml",
	})
	gotURLSet := opmlTestSet(gotURLs)
	if len(gotURLSet) != len(wantURLs) {
		t.Errorf("exported URLs = %v, want %v", gotURLs, wantURLs)
	}
	for url := range wantURLs {
		if !gotURLSet[url] {
			t.Errorf("exported OPML missing feed URL %q", url)
		}
	}

	categoryNames := opmlTestCategoryNames(exported.Body.Outlines)
	if len(categoryNames) != 2 {
		t.Fatalf("exported %d category outlines, want 2: %v\n%s", len(categoryNames), categoryNames, buf.String())
	}
	categorySet := opmlTestSet(categoryNames)
	for _, name := range []string{"Tech", "Photography"} {
		if !categorySet[name] {
			t.Errorf("exported OPML missing category %q; got %v", name, categoryNames)
		}
	}
}
