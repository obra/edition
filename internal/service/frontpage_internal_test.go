package service

import "testing"

func TestFrontPageSummaryKeepsTitlesAndShortOpeners(t *testing.T) {
	cases := map[string]string{
		"Sen. Sheldon Whitehouse (D-RI) said the bill fails. Next sentence.":                "Sen. Sheldon Whitehouse (D-RI) said the bill fails.",
		"New York Gov. Kathy Hochul vetoed the bill. More follows.":                         "New York Gov. Kathy Hochul vetoed the bill.",
		"On December 11, 2026, Sen. Ron Wyden spoke on the floor. Then more.":               "On December 11, 2026, Sen. Ron Wyden spoke on the floor.",
		"Military Judge Col. Matthew Fitzgerald ruled on Friday. Appeals next.":             "Military Judge Col. Matthew Fitzgerald ruled on Friday.",
		"It rained. The storm moved north toward New England over the weekend. Later text.": "It rained. The storm moved north toward New England over the weekend.",
	}
	for in, want := range cases {
		if got := frontPageSummary(in); got != want {
			t.Errorf("frontPageSummary(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPublicationNameUsesOutletNames(t *testing.T) {
	cases := []struct{ label, feedTitle, kind, url, want string }{
		{"Technology", "Technology", "rss", "https://www.nytimes.com/2026/12/28/technology/x.html", "New York Times"},
		{"Tech", "Tech", "rss", "https://mashable.com/article/x", "Mashable"},
		{"Technology | The Guardian", "Technology | The Guardian", "rss", "https://www.theguardian.com/technology/x", "The Guardian"},
		{"nytimes.visitlink.me", "Bluesky Links", "social", "https://nytimes.visitlink.me/hn7uJi", "New York Times"},
		{"cnn.it", "Bluesky Links", "social", "https://cnn.it/abc", "CNN"},
		{"edition.cnn.com", "Bluesky Links", "social", "https://edition.cnn.com/2026/x", "CNN"},
		{"news.mongabay.com", "Bluesky Links", "social", "https://news.mongabay.com/x", "Mongabay"},
		{"Some Blog", "Some Blog", "rss", "https://someblog.example/post", "Some Blog"},
		{"bit.ly", "Bluesky Links", "social", "https://bit.ly/x", "bit.ly"},
	}
	for _, c := range cases {
		if got := publicationName(c.label, c.feedTitle, c.kind, c.url); got != c.want {
			t.Errorf("publicationName(%q, %q, %q, %q) = %q, want %q", c.label, c.feedTitle, c.kind, c.url, got, c.want)
		}
	}
}
