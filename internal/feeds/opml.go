package feeds

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"strings"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
)

// OPMLService imports and exports feed subscriptions in OPML 2.0 format.
type OPMLService struct {
	pool db.DB
}

// NewOPMLService returns an OPMLService backed by pool.
func NewOPMLService(pool db.DB) *OPMLService {
	return &OPMLService{pool: pool}
}

var _ model.OPMLCodec = (*OPMLService)(nil)

// opmlOutline is one outline element, used for both parsing and writing.
type opmlOutline struct {
	Text     string        `xml:"text,attr"`
	Title    string        `xml:"title,attr"`
	Type     string        `xml:"type,attr,omitempty"`
	XMLURL   string        `xml:"xmlUrl,attr,omitempty"`
	HTMLURL  string        `xml:"htmlUrl,attr,omitempty"`
	Outlines []opmlOutline `xml:"outline,omitempty"`
}

type opmlDocument struct {
	XMLName xml.Name `xml:"opml"`
	Version string   `xml:"version,attr,omitempty"`
	Head    opmlHead `xml:"head"`
	Body    opmlBody `xml:"body"`
}

type opmlHead struct {
	Title string `xml:"title"`
}

type opmlBody struct {
	Outlines []opmlOutline `xml:"outline"`
}

// opmlEntry is one feed outline flattened during import.
type opmlEntry struct {
	url      string
	title    string
	siteURL  string
	category string
}

// ImportOPML inserts the feeds in an OPML 2.0 document, creating categories
// from folder outlines. It returns the number of newly inserted feeds.
func (s *OPMLService) ImportOPML(ctx context.Context, r io.Reader) (int, error) {
	var doc opmlDocument
	if err := xml.NewDecoder(r).Decode(&doc); err != nil {
		return 0, fmt.Errorf("parse OPML: %w", err)
	}

	entries := []opmlEntry{}
	categories := []string{}
	seenCategories := make(map[string]bool)
	var walk func([]opmlOutline, string)
	walk = func(outlines []opmlOutline, category string) {
		for _, outline := range outlines {
			if url := strings.TrimSpace(outline.XMLURL); url != "" {
				entries = append(entries, opmlEntry{
					url:      url,
					title:    firstNonEmpty(outline.Text, outline.Title, url),
					siteURL:  strings.TrimSpace(outline.HTMLURL),
					category: category,
				})
				continue
			}
			name := firstNonEmpty(outline.Text, outline.Title, category)
			if name != "" && !seenCategories[name] {
				seenCategories[name] = true
				categories = append(categories, name)
			}
			walk(outline.Outlines, name)
		}
	}
	walk(doc.Body.Outlines, "")

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin OPML import: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	categoryIDs := make(map[string]int64, len(categories))
	for _, name := range categories {
		if _, err := tx.Exec(ctx,
			`INSERT INTO categories (name) VALUES ($1) ON CONFLICT (name) DO NOTHING`,
			name,
		); err != nil {
			return 0, fmt.Errorf("upsert category %q: %w", name, err)
		}
		var id int64
		if err := tx.QueryRow(ctx,
			`SELECT id FROM categories WHERE name = $1`, name,
		).Scan(&id); err != nil {
			return 0, fmt.Errorf("look up category %q: %w", name, err)
		}
		categoryIDs[name] = id
	}

	inserted := 0
	for _, entry := range entries {
		var categoryID *int64
		if entry.category != "" {
			id := categoryIDs[entry.category]
			categoryID = &id
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO feeds (kind, url, title, site_url, category_id)
			VALUES ('rss', $1, $2, NULLIF($3, ''), $4)
			ON CONFLICT (url) DO NOTHING`,
			entry.url, entry.title, entry.siteURL, categoryID,
		)
		if err != nil {
			return 0, fmt.Errorf("insert feed %q: %w", entry.url, err)
		}
		inserted += int(tag.RowsAffected())
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit OPML import: %w", err)
	}
	return inserted, nil
}

// ExportOPML writes every feed as an OPML 2.0 document, grouped by category.
func (s *OPMLService) ExportOPML(ctx context.Context, w io.Writer) error {
	rows, err := s.pool.Query(ctx, `
		SELECT f.url, f.title, COALESCE(f.site_url, ''), COALESCE(c.name, '')
		FROM feeds f
		LEFT JOIN categories c ON c.id = f.category_id
		ORDER BY c.name NULLS LAST, f.title`)
	if err != nil {
		return fmt.Errorf("query feeds for OPML: %w", err)
	}
	defer rows.Close()

	body := opmlBody{Outlines: []opmlOutline{}}
	group := -1
	for rows.Next() {
		var url, title, siteURL, category string
		if err := rows.Scan(&url, &title, &siteURL, &category); err != nil {
			return fmt.Errorf("scan feed for OPML: %w", err)
		}

		feed := opmlOutline{Text: title, Title: title, Type: "rss", XMLURL: url, HTMLURL: siteURL}
		if category == "" {
			body.Outlines = append(body.Outlines, feed)
			group = -1
			continue
		}
		if group < 0 || body.Outlines[group].Text != category {
			body.Outlines = append(body.Outlines, opmlOutline{Text: category, Title: category})
			group = len(body.Outlines) - 1
		}
		body.Outlines[group].Outlines = append(body.Outlines[group].Outlines, feed)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate feeds for OPML: %w", err)
	}

	doc := opmlDocument{
		Version: "2.0",
		Head:    opmlHead{Title: "Edition subscriptions"},
		Body:    body,
	}
	if _, err := io.WriteString(w, xml.Header); err != nil {
		return fmt.Errorf("write OPML declaration: %w", err)
	}
	encoder := xml.NewEncoder(w)
	encoder.Indent("", "  ")
	if err := encoder.Encode(doc); err != nil {
		return fmt.Errorf("encode OPML: %w", err)
	}
	return nil
}

// firstNonEmpty returns the first value that is non-empty after trimming.
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
