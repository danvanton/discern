package selector

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/danvanton/discern/internal/format"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
)

// PartGuess is what a disc suggests about being one part of a movie split
// across discs (decision D75): part Number of Of, and why. Number is 0 when
// only the main title's length suggests it, so the disc's number is unknown.
// It is a suggestion for the user to confirm, never acted on alone.
type PartGuess struct {
	Number, Of int
	Why        string
}

// partWord finds "Disc 1", "D1", "Part 1", "Pt 2", optionally followed by
// "of 2" or "/2", as a word of its own in a disc's name or volume label
// (THE_WHOLE_BLOODY_AFFAIR_UHD_D1).
var partWord = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(disc|disk|part|pt|d)[ _.-]*([1-9])(?:[ _.-]*(?:of|/)[ _.-]*([2-9]))?(?:$|[^a-z0-9])`)

// maxLabelQuoted bounds the disc's name or label as the reason quotes it:
// it is disc data, saved with the selection and shown on the page.
const maxLabelQuoted = 80

// The length clues: a part is feature-length on its own, and well under the
// whole film. An extras disc's longest title is short, and a single-disc
// cut is near the film's runtime.
const (
	partMinLength = 40 * time.Minute
	partShare     = 0.6
)

// SuggestPart says whether the disc d, with titles chosen, looks like one
// part of the split movie m (nil when unknown; its Runtime 0 when unknown).
// The name clue is "Disc 1", "D1" or "Part 1" in the disc's name or label;
// the length clue is one chosen title of 40 minutes or more that is under 60%
// of the runtime. With the runtime known, the main title must be short;
// without it, "Disc 1" or "D1" alone suggests a part, but "Part 1" doesn't:
// whole films are called that (Deathly Hallows: Part 1). Nor does a part
// number that is in the movie's own title.
func SuggestPart(d *makemkv.Disc, titles []int, m *jobs.Movie) (PartGuess, bool) {
	runtime := 0
	if m != nil {
		runtime = m.Runtime
	}
	if d == nil || len(titles) != 1 {
		return PartGuess{}, false
	}
	var length time.Duration
	for _, t := range d.Titles {
		if t.Index == titles[0] {
			length = t.Duration
		}
	}
	if length < partMinLength {
		return PartGuess{}, false
	}
	film := time.Duration(runtime) * time.Minute
	short := runtime > 0 && float64(length) < partShare*float64(film)
	if runtime > 0 && !short {
		return PartGuess{}, false
	}
	for _, label := range []string{d.Name, d.Volume} {
		w := partWord.FindStringSubmatch(label)
		if w == nil {
			continue
		}
		word := strings.ToLower(w[1])
		if (word == "part" || word == "pt") && !short {
			continue // a whole film can be called "Part 1"
		}
		if m != nil && strings.Contains(squash(m.Title), squash(w[1]+w[2])) {
			continue // the movie's own title says it
		}
		n, _ := strconv.Atoi(w[2])
		of := 2
		if w[3] != "" {
			of, _ = strconv.Atoi(w[3])
		}
		if n > of {
			continue // "Disc 3 of 2" isn't a part number
		}
		why := fmt.Sprintf("the disc calls itself %q", clip(label, maxLabelQuoted))
		if short {
			why += fmt.Sprintf(", and its main title is %s of the film's %s", format.Clock(length), format.Clock(film))
		}
		return PartGuess{Number: n, Of: of, Why: why}, true
	}
	if short {
		return PartGuess{Of: 2, Why: fmt.Sprintf("its main title is %s of the film's %s", format.Clock(length), format.Clock(film))}, true
	}
	return PartGuess{}, false
}

// squash keeps a name's letters and digits, lower-cased, so "Part 1",
// "PART_1" and "Part-1" compare equal.
func squash(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// clip cuts s to at most n runes.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
