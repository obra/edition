package db

import (
	"strings"
	"unicode"
)

// SQL fragments for the few constructs Postgres and SQLite spell differently.
// Everything else in Edition's SQL is shared: SQLite 3.54 supports
// RETURNING, ON CONFLICT, FILTER, window functions, ->> and string_agg, and
// the SQLite adapter registers now(), greatest() and least().
//
// Each helper takes SQL expressions (usually a column and a $n placeholder)
// and returns an expression or clause for this dialect.

// Cast annotates expr with a Postgres type, for parameters Postgres cannot
// type on its own (for example "$1" inside unnest, or a jsonb literal).
// SQLite is dynamically typed, so it returns expr unchanged. Do not use it
// for casts that change a value, such as integer to float before a
// division; write CAST(x AS REAL) there, which both dialects support.
func (d Dialect) Cast(expr, pgType string) string {
	if d == SQLite {
		return expr
	}
	return expr + "::" + pgType
}

// InArray returns a condition that is true when expr equals an element of
// the array parameter param. Pass the array as a []int64 or []string
// argument.
func (d Dialect) InArray(expr, param string) string {
	if d == SQLite {
		return expr + " IN (SELECT value FROM json_each(" + param + "))"
	}
	return expr + " = ANY(" + param + ")"
}

// NotInArray is the negation of InArray.
func (d Dialect) NotInArray(expr, param string) string {
	if d == SQLite {
		return expr + " NOT IN (SELECT value FROM json_each(" + param + "))"
	}
	return "NOT (" + expr + " = ANY(" + param + "))"
}

// ArrayOverlaps returns a condition that is true when the array column col
// and the array parameter param share an element.
func (d Dialect) ArrayOverlaps(col, param string) string {
	if d == SQLite {
		return "EXISTS (SELECT 1 FROM json_each(" + col + ") AS c JOIN json_each(" + param +
			") AS p ON c.value = p.value)"
	}
	return col + " && " + param
}

// ArrayElements returns a table expression yielding one row per element of
// the array expression arr, in a column named value.
func (d Dialect) ArrayElements(arr string) string {
	if d == SQLite {
		return "json_each(" + arr + ")"
	}
	return "unnest(" + arr + ") AS value"
}

// ForUpdateSkipLocked returns the row-locking clause that lets concurrent
// workers claim different rows. SQLite needs none: its transactions take the
// database write lock up front.
func (d Dialect) ForUpdateSkipLocked() string {
	if d == SQLite {
		return ""
	}
	return "FOR UPDATE SKIP LOCKED"
}

// ForShare returns a shared row-locking clause, or nothing on SQLite.
func (d Dialect) ForShare() string {
	if d == SQLite {
		return ""
	}
	return "FOR SHARE"
}

// ForUpdate returns a row-locking clause, or nothing on SQLite.
func (d Dialect) ForUpdate() string {
	if d == SQLite {
		return ""
	}
	return "FOR UPDATE"
}

// AddSeconds returns the timestamp expression ts shifted by the numeric
// expression secs, in seconds.
func (d Dialect) AddSeconds(ts, secs string) string {
	if d == SQLite {
		return "add_seconds(" + ts + ", " + secs + ")"
	}
	return "(" + ts + " + (" + secs + ") * interval '1 second')"
}

// EpochSeconds returns the Unix time of the timestamp expression ts, in
// fractional seconds.
func (d Dialect) EpochSeconds(ts string) string {
	if d == SQLite {
		return "epoch_seconds(" + ts + ")"
	}
	return "extract(epoch from " + ts + ")::double precision"
}

// CosineDistance returns 1 - cosine similarity between two vector
// expressions. On Postgres it uses pgvector's <=> operator, so an HNSW index
// on a matching expression can serve ORDER BY. SQLite scans and computes
// the distance in Go.
func (d Dialect) CosineDistance(a, b string) string {
	if d == SQLite {
		return "cosine_distance(" + a + ", " + b + ")"
	}
	return "(" + a + " <=> " + b + ")"
}

// ArticleMatches returns a condition that is true when the articles row
// aliased alias matches the full-text search parameter param. Pass the
// argument through SearchArg first.
func (d Dialect) ArticleMatches(alias, param string) string {
	if d == SQLite {
		return alias + ".id IN (SELECT rowid FROM articles_fts WHERE articles_fts MATCH " + param + ")"
	}
	return alias + ".search_tsv @@ websearch_to_tsquery('english', " + param + ")"
}

// SearchArg prepares a user's search text for ArticleMatches. Postgres
// parses it with websearch_to_tsquery. SQLite gets an equivalent FTS5
// query built from the same syntax: words are ANDed, "quoted text" is a
// phrase, or between terms alternates, and -word or -"phrase" excludes.
// Every term is quoted, so other punctuation cannot form FTS5 syntax.
//
// FTS5 cannot negate on its own, so a query with only excluded terms
// matches nothing on SQLite, while Postgres returns everything else.
// Exclusions apply to the whole query rather than to one side of an or.
func (d Dialect) SearchArg(query string) string {
	if d != SQLite {
		return query
	}
	var include, exclude []string
	for _, tok := range websearchTokens(query) {
		switch {
		case tok.negated:
			exclude = append(exclude, ftsPhrase(tok.words))
		case tok.or:
			// Drop a leading or doubled or; a trailing one is trimmed below.
			if len(include) > 0 && include[len(include)-1] != "OR" {
				include = append(include, "OR")
			}
		case tok.phrase:
			include = append(include, ftsPhrase(tok.words))
		default:
			for _, w := range tok.words {
				include = append(include, ftsPhrase([]string{w}))
			}
		}
	}
	if len(include) > 0 && include[len(include)-1] == "OR" {
		include = include[:len(include)-1]
	}
	if len(include) == 0 {
		// An empty FTS5 phrase is valid and matches nothing.
		return `""`
	}
	out := "(" + strings.Join(include, " ") + ")"
	for _, phrase := range exclude {
		out += " NOT " + phrase
	}
	return out
}

// websearchToken is one unit of websearch syntax: a bare word group, a
// quoted phrase, or the or operator, optionally negated with a leading -.
type websearchToken struct {
	words   []string
	phrase  bool
	negated bool
	or      bool
}

// websearchTokens splits query into websearch tokens. Tokens with no
// letters or digits are dropped.
func websearchTokens(query string) []websearchToken {
	var tokens []websearchToken
	rest := query
	for {
		rest = strings.TrimLeftFunc(rest, unicode.IsSpace)
		if rest == "" {
			return tokens
		}
		negated := false
		if rest[0] == '-' {
			negated = true
			rest = rest[1:]
		}
		var raw string
		phrase := strings.HasPrefix(rest, `"`)
		if phrase {
			body := rest[1:]
			end := strings.IndexByte(body, '"')
			if end < 0 {
				end = len(body)
				rest = ""
			} else {
				rest = body[end+1:]
			}
			raw = body[:end]
		} else {
			end := strings.IndexFunc(rest, func(r rune) bool { return unicode.IsSpace(r) || r == '"' })
			if end < 0 {
				end = len(rest)
			}
			raw, rest = rest[:end], rest[end:]
		}
		if !phrase && !negated && strings.EqualFold(raw, "or") {
			tokens = append(tokens, websearchToken{or: true})
			continue
		}
		words := searchWords(raw)
		if len(words) == 0 {
			continue
		}
		tokens = append(tokens, websearchToken{words: words, phrase: phrase, negated: negated})
	}
}

func searchWords(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
}

// ftsPhrase quotes words as one FTS5 phrase. Words hold only letters and
// digits, so they never contain a quote.
func ftsPhrase(words []string) string {
	return `"` + strings.Join(words, " ") + `"`
}
