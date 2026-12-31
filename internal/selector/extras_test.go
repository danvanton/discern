package selector

import (
	"maps"
	"testing"

	"github.com/danvanton/discern/internal/makemkv"
)

// Which titles repeat another's video, and which of the two is left out
// (decision D123).
func TestExtraRepeats(t *testing.T) {
	title := func(n int, segs string) makemkv.Title {
		return makemkv.Title{Index: n, SourceFile: "00800.mpls", SegmentMap: segs}
	}
	film := title(0, "1-10")
	all := func(ts []makemkv.Title) map[int]bool {
		m := map[int]bool{}
		for _, t := range ts {
			m[t.Index] = true
		}
		return m
	}
	for _, c := range []struct {
		name    string
		offered []makemkv.Title
		unnamed []int
		want    map[int]string
	}{
		{"a Play All and its parts",
			[]makemkv.Title{title(1, "20-22"), title(2, "20"), title(3, "21"), title(4, "22")}, nil,
			map[int]string{1: "Plays titles 2, 3 and 4 together"}},
		{"parts that leave some of it out are the ones marked",
			[]makemkv.Title{title(1, "20-22"), title(2, "20")}, nil,
			map[int]string{2: "Part of title 1"}},
		{"the same video twice", []makemkv.Title{title(3, "20,21"), title(5, "21,20")}, nil,
			map[int]string{5: "The same video as title 3"}},
		{"part of the film", []makemkv.Title{title(1, "4"), title(2, "30")}, nil,
			map[int]string{1: "Part of the film"}},
		{"nothing in common", []makemkv.Title{title(1, "20,21"), title(2, "21,22")}, nil, nil},
		{"a named title isn't left out for unnamed ones",
			[]makemkv.Title{title(1, "20,21"), title(2, "20"), title(3, "21")}, []int{2, 3},
			map[int]string{2: "Part of title 1", 3: "Part of title 1"}},
		{"of two with the same video, the named one is kept",
			[]makemkv.Title{title(1, "20"), title(2, "20")}, []int{1},
			map[int]string{1: "The same video as title 2"}},
		{"a segment map that can't be read says nothing",
			[]makemkv.Title{title(1, "x"), title(2, "")}, nil, nil},
	} {
		named := all(c.offered)
		for _, n := range c.unnamed {
			named[n] = false
		}
		if got := ExtraRepeats(&film, c.offered, named); !maps.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}

	// A DVD's segments are numbered within each title: they aren't compared.
	dvd := []makemkv.Title{{Index: 1, SegmentMap: "1-3"}, {Index: 2, SegmentMap: "1"}}
	if got := ExtraRepeats(&makemkv.Title{SegmentMap: "1-9"}, dvd, all(dvd)); len(got) != 0 {
		t.Errorf("on a DVD: %v", got)
	}
}
