package library

import (
	"regexp"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
)

var folder = cases.Fold()

// Normalize is BP-ID-04: Unicode NFC, trimmed, case-folded, whitespace runs collapsed.
func Normalize(s string) string {
	return strings.Join(strings.Fields(folder.String(norm.NFC.String(s))), " ")
}

// Translit spells out the Latin letters that NFKD does not split into a base letter and a mark (as Navidrome does),
// for search and the letter index: "Ørkenrock" is under O, "ghost" finds "Ghøstkid".
var Translit = strings.NewReplacer("ø", "o", "Ø", "O", "æ", "ae", "Æ", "AE", "œ", "oe", "Œ", "OE", "ß", "ss", "ẞ", "SS",
	"đ", "d", "Đ", "D", "ð", "d", "Ð", "D", "þ", "th", "Þ", "TH", "ł", "l", "Ł", "L", "ı", "i", "ħ", "h", "Ħ", "H",
	"ŋ", "n", "Ŋ", "N")

// stripMarks removes combining marks after NFKD ("Béla" -> "Bela").
func stripMarks(s string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(s) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ArtistKey is BP-ID-03: the normalised name without diacritics, with "&", "+" and "and" treated alike
// ("Béla Fleck & The Flecktones" = "Bela Fleck and the Flecktones").
func ArtistKey(name string) string {
	s := Normalize(stripMarks(name))
	words := strings.Fields(strings.NewReplacer("&", " and ", "+", " and ").Replace(s))
	return strings.Join(words, " ")
}

var (
	bracketGroup = regexp.MustCompile(`\s*(\([^)]*\)|\[[^\]]*\])`)
	dashSuffix   = regexp.MustCompile(`\s+-\s+.*$`)
	featSuffix   = regexp.MustCompile(`(?i)\s+(feat\.?|ft\.?|featuring)\s.*$`)
)

// TitleKey is the song-matching key of requirements §1.2: the normalised title without bracketed groups, a trailing
// " - …" part and a trailing "feat./ft./featuring …" part. Never shown.
func TitleKey(title string) string {
	s := bracketGroup.ReplaceAllString(title, "")
	s = dashSuffix.ReplaceAllString(s, "")
	s = featSuffix.ReplaceAllString(s, "")
	if strings.TrimSpace(s) == "" {
		s = title
	}
	return Normalize(s)
}

// ignoredArticles are removed from the front of a sort name (BP-LET-01).
var ignoredArticles = []string{"The", "El", "La", "Los", "Las", "Le", "Les", "Die", "Der", "Das"}

// SortName removes a leading ignored article ("The Beatles" -> "Beatles").
func SortName(name string) string {
	n := strings.TrimSpace(name)
	for _, a := range ignoredArticles {
		if len(n) > len(a)+1 && strings.EqualFold(n[:len(a)], a) && n[len(a)] == ' ' {
			return strings.TrimSpace(n[len(a)+1:])
		}
	}
	return n
}

// Letter is the letter index rule (BP-LET-01): NFKD, drop combining marks, upper-case, first character; A–Z is its own
// letter, anything else '#'.
func Letter(sortName string) string {
	for _, r := range stripMarks(Translit.Replace(sortName)) {
		r = unicode.ToUpper(r)
		if r >= 'A' && r <= 'Z' {
			return string(r)
		}
		return "#"
	}
	return "#"
}

// SortKey is the Unicode root collation key of the folded sort name. Not safe for concurrent use by design of
// collate.Collator, so each call builds its own buffer under one shared, locked collator.
func SortKey(sortName string) []byte {
	collMu.Lock()
	defer collMu.Unlock()
	var buf collate.Buffer
	k := coll.KeyFromString(&buf, Normalize(stripMarks(sortName)))
	return append([]byte(nil), k...)
}

var (
	coll   = collate.New(language.Und)
	collMu sync.Mutex
)
