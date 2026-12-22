package identify

import (
	"regexp"
	"strings"
)

// editionWords mark a piece of a title's name as an edition's name. They
// come from the names TheDiscDB gives the cuts of films with two or more
// main titles.
var editionWords = wordsRe(`theatrical|director'?s?|extended|unrated|uncut|ultimate|collector'?s?|assembly|redux|` +
	`roadshow|imax|remastered|anniversary|criterion|open matte|cut|version|edition`)

// pieces splits "Alien (Director's Cut)", "Alien - Director's Cut" and
// "Alien: Director's Cut" at what sets the edition apart.
var pieces = regexp.MustCompile(`[()\[\]{}<>]|\s[-–—]\s|:\s`)

// plexEdition is an edition written Plex's way: "Watchmen {edition-Ultimate
// Cut}".
var plexEdition = regexp.MustCompile(`(?i)\{edition-([^{}]+)\}`)

// partOf is which disc of a split film a name ends with. Both halves are the
// same edition; "Unrated Cut 2" is another cut, and keeps its number.
var partOf = regexp.MustCompile(`(?i)[\s,–—-]+part\s+(\d+|one|two|three|four|five|six|seven|eight|nine|[ivx]+)$`)

// EditionIn finds the edition in name, TheDiscDB's name for a title of the
// movie called title (decision D109): "Alien (Director's Cut)" gives
// "Director's Cut". The movie's own title is taken out first, where it stands
// as whole words, so a film called The Final Cut has no edition and one
// called It doesn't break "Edition". It returns "" when name names none.
func EditionIn(name, title string) string {
	name = strings.ReplaceAll(name, "’", "'")
	if m := plexEdition.FindStringSubmatch(name); m != nil {
		return tidyEdition(m[1])
	}
	if title = strings.ReplaceAll(title, "’", "'"); title != "" {
		// A plain-text match, ignoring case. Not \b: it knows only ASCII
		// letters, and needs one at each end of the title.
		name = regexp.MustCompile(`(?i)(^|[^\pL\pN])`+regexp.QuoteMeta(title)+`($|[^\pL\pN])`).ReplaceAllString(name, "${1} : ${2}")
	}
	for _, p := range pieces.Split(name, -1) {
		if editionWords.MatchString(p) {
			return tidyEdition(p)
		}
	}
	return ""
}

// tidyEdition drops what isn't part of an edition's name from around it:
// spare spaces and punctuation, the disc's part number, a leading "The".
func tidyEdition(p string) string {
	const around = " -–—:,."
	p = strings.Trim(strings.Join(strings.Fields(p), " "), around)
	p = strings.Trim(partOf.ReplaceAllString(p, ""), around)
	if len(p) > 4 && strings.EqualFold(p[:4], "the ") {
		p = p[4:]
	}
	return p
}
