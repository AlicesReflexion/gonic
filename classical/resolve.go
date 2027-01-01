package classical

import (
	"strconv"

	"go.senan.xyz/gonic/lastfm"
)

// kinds of works
const (
	collection = "collection"
	piece      = "piece"
	movement   = "movement"
)

// duplicate is the variant of a second entry on MusicBrainz, which is no other version
const duplicate = "duplicate"

// maxDepth is for loops, which MusicBrainz doesn't rule out. an opera has acts, scenes and numbers
const maxDepth = 10

// work is a composition as it is in the database
type work struct {
	id    int
	extra bool // not in the catalogue of its composer
	lastfm.Composition
}

// place says where a work belongs
type place struct {
	piece    *work    // a collection if all of it is performed at once
	movement *work    // nil if it is the whole piece
	version  string   // like "arrangement". empty for the original
	path     []int    // positions of the parts, from the outermost to the movement
	within   []string // titles of the parts that the movement is in
}

// resolver finds the piece of works. it returns nil for works it doesn't know
type resolver func(mbid string) *work

// resolve goes up to the piece. if that isn't on the composer's list, but another version of something, it goes
// on from there. so an arrangement counts as the original, even if its movements are works of their own on
// MusicBrainz
func (r resolver) resolve(w *work) place {
	return r.resolveDepth(w, maxDepth)
}

func (r resolver) resolveDepth(w *work, depth int) place {
	line := r.line(w)
	below, top := line[:len(line)-1], line[len(line)-1]
	p := place{piece: top, version: top.Variant}
	if !top.Listed && depth > 0 {
		for i, part := range line {
			if original := r(part.VariantOf); original != nil {
				p, below = r.resolveDepth(original, depth-1), line[:i]
				p.version = part.Variant
				break
			}
		}
	}
	if p.version == duplicate {
		p.version = ""
	}
	for i := len(below) - 1; i >= 0; i-- {
		if p.movement != nil {
			p.within = append(p.within, p.movement.title())
		}
		p.movement = below[i]
		p.path = append(p.path, p.movement.place())
	}
	return p
}

// line returns the work and everything it is a part of, up to the piece
func (r resolver) line(w *work) []*work {
	line := []*work{w}
	for w.Kind == movement && len(line) < maxDepth {
		if w = r(w.Parent); w == nil {
			break
		}
		line = append(line, w)
	}
	return line
}

// place returns the position in the parent, or 0
func (w *work) place() int {
	if w.Position > 0 {
		return w.Position
	}
	return toNumber(w.Number) // MusicBrainz doesn't link all parts
}

// title is for parts of a piece
func (w *work) title() string {
	switch {
	case w.Part == "":
		return w.Name
	case w.Numeral == "" || w.Numeral == w.Part:
		return w.Part
	default:
		return w.Numeral + ". " + w.Part
	}
}

func toNumber(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
