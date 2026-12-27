package main

import (
	"html"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"landremote/internal/releasesig"
)

const missingUpdateNotes = "此版本未提供更新说明。"

func boundedUpdateText(s string, limit int) string {
	if len(s) > limit {
		s = s[:limit]
	}
	return strings.ToValidUTF8(s, "")
}

func limitedNote(s string, limit int) string {
	for i := range s {
		if limit == 0 {
			return strings.TrimSpace(s[:i])
		}
		limit--
	}
	return s
}

// A string comparison against two already-validated components rejects URL
// parser aliases, escaped separators and empty query or fragment delimiters.
func releaseLink(raw, repo, tag string) string {
	if repo != "" && validUpdateRepo(repo) && validUpdateTag(tag) &&
		raw == "https://github.com/"+repo+"/releases/tag/"+tag {
		return raw
	}
	return ""
}

var (
	noteComment   = regexp.MustCompile("(?s)<!--.*?(?:-->|$)")
	noteHTML      = regexp.MustCompile("<[^<>]*>")
	noteDivider   = regexp.MustCompile("^\\s*(?:-{3,}|={3,})\\s*$")
	noteReference = regexp.MustCompile("^\\s*\\[[^\\]]+\\]:\\s*.*$")
	noteLink      = regexp.MustCompile("(!?)\\[([^\\[\\]]*)\\](?:\\((?:[^()]|\\([^()]*\\))*\\)|\\[[^\\]]*\\])")
	noteURL       = regexp.MustCompile("(?i)(?:[a-z][a-z0-9+.-]*://|mailto:|www\\.|(?:release-assets|objects)\\.githubusercontent\\.com)\\S*")
	notePrefix    = regexp.MustCompile("^(?:\\s*(?:#{1,6}|>|[-*+]|[0-9]+[.)])\\s+)+")
	noteVersion   = regexp.MustCompile("(?i)^(?:landremote\\s*)?(?:(?:release|version|版本)\\s*)?v?")
	noteMarkup    = strings.NewReplacer("*", "", "~~", "", "\x60", "", "<", "", ">", "")
)

// Remove emphasis delimiters without corrupting settings such as
// auto_download that occur in code spans or ordinary prose.
func stripNoteEmphasis(s string) string {
	if !strings.Contains(s, "_") {
		return s
	}
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	var b strings.Builder
	for i, r := range s {
		if r == '_' {
			left, _ := utf8.DecodeLastRuneInString(s[:i])
			right, _ := utf8.DecodeRuneInString(s[i+1:])
			if !word(left) || !word(right) {
				continue
			}
		}
		b.WriteRune(r)
	}
	return b.String()
}

func cleanNoteLine(line string) string {
	line = strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case unicode.IsControl(r), r == '\u200e', r == '\u200f',
			r >= '\u202a' && r <= '\u202e', r >= '\u2066' && r <= '\u2069':
			return -1
		}
		return r
	}, html.UnescapeString(line))
	line = noteHTML.ReplaceAllString(line, "")
	line = noteReference.ReplaceAllString(line, "")
	line = noteLink.ReplaceAllStringFunc(line, func(link string) string {
		if link[0] == '!' {
			return ""
		}
		return link[1:strings.IndexByte(link, ']')]
	})
	line = notePrefix.ReplaceAllString(line, "")
	line = stripNoteEmphasis(noteMarkup.Replace(line))
	line = noteDivider.ReplaceAllString(line, "")
	line = noteURL.ReplaceAllString(line, "")
	return strings.Join(strings.Fields(line), " ")
}

// Keep the full, plain-text notes for the details view. The compact summary
// is independently bounded in Unicode characters, not bytes.
func releaseNotes(raw, tag string) (summary, notes string) {
	raw = boundedUpdateText(raw, 16<<10)
	raw = strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(raw, "\n")
	marker := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "<!-- more -->" {
			marker = i
			break
		}
	}
	version := releasesig.CanonicalVersion(tag)
	var items []string
	var full strings.Builder
	paragraphDone, blank := false, false
	// Preserve line indices across multiline comments so hidden text cannot
	// enter the summary or shift the boundary of the details section.
	raw = noteComment.ReplaceAllStringFunc(raw, func(comment string) string {
		return " " + strings.Repeat("\n", strings.Count(comment, "\n"))
	})
	for i, line := range strings.Split(raw, "\n") {
		text := cleanNoteLine(line)
		if text == "" {
			blank = true
			paragraphDone = len(items) != 0
			continue
		}
		if noteVersion.ReplaceAllString(strings.Trim(text, "# "), "") == version {
			continue
		}
		if full.Len() > 0 {
			full.WriteByte('\n')
			if blank {
				full.WriteByte('\n')
			}
		}
		blank = false
		full.WriteString(text)
		if marker >= 0 && i < marker && len(items) < 4 || marker < 0 && !paragraphDone {
			items = append(items, text)
		}
	}
	notes = boundedUpdateText(full.String(), 16<<10)
	if notes == "" {
		notes = missingUpdateNotes
	}
	switch {
	case len(items) == 0:
		summary = missingUpdateNotes
	case marker >= 0:
		summary = limitedNote(strings.Join(items, "\n"), 600)
	default:
		summary = limitedNote(strings.Join(items, " "), 240)
	}
	return summary, notes
}
