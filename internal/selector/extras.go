package selector

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/danvanton/discern/internal/makemkv"
)

// ExtraRepeats says which of the titles offered as extras hold video that
// another title has too (decision D123), so a "Play All" and its parts
// aren't both kept by accident: by title number, in words for the page. Of
// such a pair only one is marked, the one better left out:
//   - a title that others together make up, as a "Play All" is: its parts
//     each have a name of their own;
//   - a title that is part of the film, or of a longer one;
//   - the later of two that play the same video.
//
// A title in named (TheDiscDB gives its name) is only compared with the film
// and the other named ones: it isn't left out for a title nobody can name.
//
// It compares Blu-ray playlists by their segments, the disc's clip files. A
// DVD's segments are numbered within each title, so they say nothing.
func ExtraRepeats(film *makemkv.Title, offered []makemkv.Title, named map[int]bool) map[int]string {
	clips := map[int]map[int]bool{} // title -> its clips
	var ts []makemkv.Title
	for _, t := range offered {
		if c := clipSet(t); len(c) > 0 {
			clips[t.Index] = c
			ts = append(ts, t)
		}
	}
	// peers are the titles t is compared with.
	peers := func(t makemkv.Title) []makemkv.Title {
		var out []makemkv.Title
		for _, o := range ts {
			if o.Index != t.Index && (named[o.Index] || !named[t.Index]) {
				out = append(out, o)
			}
		}
		return out
	}
	// parts are the titles inside t that together make up all of it.
	parts := func(t makemkv.Title) []int {
		var in []int
		covered := map[int]bool{}
		for _, o := range peers(t) {
			if len(clips[o.Index]) < len(clips[t.Index]) && within(clips[o.Index], clips[t.Index]) {
				in = append(in, o.Index)
				for c := range clips[o.Index] {
					covered[c] = true
				}
			}
		}
		if len(covered) < len(clips[t.Index]) {
			return nil
		}
		return in
	}
	whole := map[int][]int{}
	for _, t := range ts {
		if p := parts(t); p != nil {
			whole[t.Index] = p
		}
	}
	var filmClips map[int]bool
	if film != nil {
		filmClips = clipSet(*film)
	}
	out := map[int]string{}
	for _, t := range ts {
		mine := clips[t.Index]
		if p := whole[t.Index]; p != nil {
			out[t.Index] = "Plays titles " + numbers(p) + " together"
			continue
		}
		if len(filmClips) > 0 && within(mine, filmClips) {
			out[t.Index] = "Part of the film"
			continue
		}
		for _, o := range peers(t) {
			theirs := clips[o.Index]
			if whole[o.Index] != nil || !within(mine, theirs) {
				continue
			}
			if len(mine) < len(theirs) {
				out[t.Index] = fmt.Sprintf("Part of title %d", o.Index)
				break
			}
			if o.Index < t.Index || (named[o.Index] && !named[t.Index]) {
				out[t.Index] = fmt.Sprintf("The same video as title %d", o.Index)
				break
			}
		}
	}
	return out
}

// clipSet is a Blu-ray title's clips; nil for any other title, and when its
// segment map can't be read.
func clipSet(t makemkv.Title) map[int]bool {
	if !t.BluRaySource() {
		return nil
	}
	segs, err := t.Segments()
	if err != nil {
		return nil
	}
	set := map[int]bool{}
	for _, s := range segs {
		set[s] = true
	}
	return set
}

func within(a, b map[int]bool) bool {
	if len(a) > len(b) {
		return false
	}
	for c := range a {
		if !b[c] {
			return false
		}
	}
	return true
}

// numbers lists title numbers: "3, 4 and 5", at most a few of them.
func numbers(idx []int) string {
	slices.Sort(idx)
	var s []string
	for _, i := range idx {
		s = append(s, strconv.Itoa(i))
	}
	const most = 6
	if len(s) > most {
		return fmt.Sprintf("%s and %d more", strings.Join(s[:most], ", "), len(s)-most)
	}
	if len(s) < 2 {
		return strings.Join(s, "")
	}
	return strings.Join(s[:len(s)-1], ", ") + " and " + s[len(s)-1]
}
