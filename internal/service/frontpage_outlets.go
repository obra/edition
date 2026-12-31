package service

import "strings"

// frontPageOutletNames maps a publication's domain to the name the Front Page
// shows for it. Feed titles often name a section ("Technology", "Tech") and
// Bluesky link cards only carry a domain, so known outlets get a proper name.
var frontPageOutletNames = map[string]string{
	// News
	"nytimes.com": "New York Times", "washingtonpost.com": "Washington Post", "wsj.com": "Wall Street Journal",
	"latimes.com": "Los Angeles Times", "theguardian.com": "The Guardian", "ft.com": "Financial Times",
	"bloomberg.com": "Bloomberg", "reuters.com": "Reuters", "apnews.com": "AP News", "npr.org": "NPR",
	"cnn.com": "CNN", "cnbc.com": "CNBC", "nbcnews.com": "NBC News", "abcnews.go.com": "ABC News",
	"cbsnews.com": "CBS News", "ms.now": "MS NOW", "bbc.co.uk": "BBC", "bbc.com": "BBC",
	"abc.net.au": "ABC Australia", "the-independent.com": "The Independent", "independent.co.uk": "The Independent",
	"politico.com": "Politico", "politico.eu": "Politico Europe", "axios.com": "Axios", "semafor.com": "Semafor",
	"theatlantic.com": "The Atlantic", "newrepublic.com": "The New Republic", "prospect.org": "The American Prospect",
	"economist.com": "The Economist", "time.com": "Time", "fortune.com": "Fortune", "newsweek.com": "Newsweek",
	"thehill.com": "The Hill", "vox.com": "Vox", "slate.com": "Slate", "salon.com": "Salon",
	"huffpost.com": "HuffPost", "motherjones.com": "Mother Jones", "propublica.org": "ProPublica",
	"usatoday.com": "USA Today", "nypost.com": "New York Post", "businessinsider.com": "Business Insider",
	"talkingpointsmemo.com": "Talking Points Memo", "theconversation.com": "The Conversation",
	"commondreams.org": "Common Dreams", "truthout.org": "Truthout", "dailykos.com": "Daily Kos",
	"defector.com": "Defector", "zeteo.com": "Zeteo", "boltsmag.org": "Bolts", "liberalcurrents.com": "Liberal Currents",
	"theonion.com": "The Onion", "mongabay.com": "Mongabay", "gothamist.com": "Gothamist", "vulture.com": "Vulture",
	"wnycstudios.org": "WNYC Studios", "rollingstone.com": "Rolling Stone", "variety.com": "Variety",
	"cbc.ca": "CBC", "kyivindependent.com": "Kyiv Independent", "forbes.com": "Forbes", "coindesk.com": "CoinDesk",
	"marketscreener.com": "MarketScreener",
	"abcnews.com":        "ABC News", "aljazeera.com": "Al Jazeera", "kqed.org": "KQED", "bellingcat.com": "Bellingcat",
	"theintercept.com": "The Intercept", "thehackernews.com": "The Hacker News",
	// Law and policy
	"lawfaremedia.org": "Lawfare", "justsecurity.org": "Just Security", "democracydocket.com": "Democracy Docket",
	"electionlawblog.org": "Election Law Blog", "techpolicy.press": "Tech Policy Press", "eff.org": "EFF",
	"emptywheel.net": "Emptywheel", "courtlistener.com": "CourtListener", "reason.com": "Reason",
	// Tech
	"theverge.com": "The Verge", "arstechnica.com": "Ars Technica", "wired.com": "Wired", "techcrunch.com": "TechCrunch",
	"engadget.com": "Engadget", "gizmodo.com": "Gizmodo", "mashable.com": "Mashable", "lifehacker.com": "Lifehacker",
	"9to5mac.com": "9to5Mac", "macrumors.com": "MacRumors", "makeuseof.com": "MakeUseOf",
	"digitaltrends.com": "Digital Trends", "geekwire.com": "GeekWire", "futurism.com": "Futurism",
	"techrepublic.com": "TechRepublic", "techradar.com": "TechRadar", "thenextweb.com": "The Next Web",
	"theinformation.com": "The Information", "restofworld.org": "Rest of World", "404media.co": "404 Media",
	"technologyreview.com": "MIT Technology Review", "techdirt.com": "Techdirt", "slashdot.org": "Slashdot",
	"techmeme.com": "Techmeme", "torrentfreak.com": "TorrentFreak", "krebsonsecurity.com": "Krebs on Security",
	"pluralistic.net": "Pluralistic", "walledculture.org": "Walled Culture", "techviral.net": "Tech Viral",
	"bleepingcomputer.com": "BleepingComputer", "windowscentral.com": "Windows Central", "neowin.net": "Neowin",
	"polygon.com": "Polygon", "securityaffairs.com": "Security Affairs", "cybersecuritynews.com": "Cybersecurity News",
	// Platforms
	"github.com": "GitHub", "youtube.com": "YouTube", "youtu.be": "YouTube", "wikipedia.org": "Wikipedia",
	"reddit.com": "Reddit", "x.com": "X", "instagram.com": "Instagram", "tiktok.com": "TikTok",
	"archive.org": "Internet Archive", "arxiv.org": "arXiv", "substack.com": "Substack",
}

// outletName returns the known outlet name for a host, also matching its
// subdomains ("edition.cnn.com" -> "CNN"). It returns "" for unknown hosts.
func outletName(host string) string {
	host = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(host)), "www.")
	for host != "" {
		if name, ok := frontPageOutletNames[host]; ok {
			return name
		}
		_, rest, found := strings.Cut(host, ".")
		if !found || !strings.Contains(rest, ".") {
			return ""
		}
		host = rest
	}
	return ""
}
