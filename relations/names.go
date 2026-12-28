package relations

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// the sources spell names in their own ways, and most songs from Genius come without an MBID. so names
// are compared without case, accents and punctuation. the rules are those of the shim, see
// lfmshim/relations.py there

// additions to a title that leave it the same recording
var (
	featuringEnd = regexp.MustCompile(`(?i)\s+(?:feat\.|ft\.|featuring)\s[^()\[\]]*?(\s*[(\[]|\s+[-–—]\s|$)`)
	featuring    = regexp.MustCompile(`(?i)\s*[(\[](?:feat|ft|featuring)\b[^)\]]*[)\]]`)
	remaster     = regexp.MustCompile(`(?i)\s*[(\[](?:\d{4}\s+)?(?:digital(?:ly)?\s+)?remaster(?:ed)?(?:\s+\d{4})?(?:\s+version)?[)\]]` +
		`|\s+[-–—]\s+(?:\d{4}\s+)?(?:digital(?:ly)?\s+)?remaster(?:ed)?(?:\s+\d{4})?(?:\s+version)?$`)
)

// joins are what can be between two artists. they can also be part of a name, like the comma in "Tyler,
// the Creator"
var joins = regexp.MustCompile(`(?i)\s+(?:feat\.?|ft\.?|featuring|with|and|x|vs\.?|[+&/×])\s+|[,;、]`)

func nameKey(name string) string {
	if !isASCII(name) {
		// only these marks. Japanese has its own, and they change the letter
		name = norm.NFC.String(strings.Map(func(r rune) rune {
			if r >= 0x300 && r <= 0x36f {
				return -1
			}
			return r
		}, norm.NFKD.String(name)))
	}
	words := strings.FieldsFunc(strings.ToLower(strings.ReplaceAll(name, "&", " and ")), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '_'
	})
	for i, word := range words {
		if word == "part" {
			words[i] = "pt"
		}
	}
	if len(words) == 0 {
		return strings.ToLower(strings.TrimSpace(name)) // like "!!!"
	}
	return strings.Join(words, " ")
}

func isASCII(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r >= utf8.RuneSelf })
}

func titleKey(title string) string {
	plain := title
	lower := strings.ToLower(title)
	if strings.Contains(lower, "feat") || strings.Contains(lower, "ft") {
		plain = featuring.ReplaceAllString(featuringEnd.ReplaceAllString(plain, "$1"), "")
	}
	if strings.Contains(lower, "remaster") {
		plain = remaster.ReplaceAllString(plain, "")
	}
	if plain = strings.TrimSpace(plain); plain == "" {
		plain = title
	}
	return nameKey(plain)
}

func artistKey(artist string) string {
	return strings.TrimPrefix(nameKey(artist), "the ")
}

// leadKeys returns the keys of everyone who could be the main artist of a credit: the whole of it, and
// what comes before each join. guests are left out, as "Intro" by a guest is another song
func leadKeys(credit string) []string {
	keys := []string{artistKey(credit)}
	for i := 0; ; i++ {
		join := joins.FindStringIndex(credit[i:])
		if join == nil {
			return keys
		}
		i += join[0] // the next one can overlap, as in "Lil Nas X feat. Billy Ray Cyrus"
		if key := artistKey(credit[:i]); key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
}
