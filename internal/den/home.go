package den

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/gitinfo"
)

// Home is the directory a den, or the data of a removed one, belongs to.
type Home struct {
	Name  string
	Dir   string
	DirID string // see api.LastingID; empty if unknown
	Used  time.Time
	Kept  bool // the den is removed and only its data is left
}

// Missing reports whether nothing is at the path of the directory now.
func (h Home) Missing() bool {
	_, err := os.Stat(h.Dir)
	return errors.Is(err, os.ErrNotExist)
}

// Away reports whether nothing or another directory is at that path now.
func (h Home) Away() bool {
	now := api.LastingID(h.Dir)
	return h.Missing() || h.DirID != "" && now != "" && now != h.DirID
}

// Place says how a directory and a den fit together.
type Place int

const (
	Nowhere  Place = iota // there is no den for the directory
	AtHome                // the den was made for it
	Moved                 // the den was made for it when it had another path
	Replaced              // the den was made for another directory with the same path
)

// Found is the den responsible for a directory.
type Found struct {
	Home
	Place Place
	At    string   // the project directory: the one that was asked for, or a parent
	Rival []string // kept data that fits as well, if it is unknown which was used last
}

// Locate finds the den responsible for a directory: the one of the directory itself
// or of its closest parent. A linked git worktree is a checkout of its own, so the
// search never leaves it to pick the den of the main checkout.
func Locate(homes []Home, dir string) Found {
	for {
		if f := locateAt(homes, dir); f.Place != Nowhere {
			return f
		}
		if r, ok := gitinfo.At(dir); ok && r.Worktree {
			return Found{}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return Found{}
		}
		dir = parent
	}
}

// locateAt picks the best fit for one directory. Its identity counts more than its
// path: after `mv shop old; mv new shop`, the den of new belongs to shop.
func locateAt(homes []Home, dir string) (best Found) {
	id, top := api.LastingID(dir), 0
	for _, h := range homes {
		here, same := h.Dir == dir, id != "" && h.DirID == id
		if same && !here && !h.Away() {
			continue // one directory with two paths, or a snapshot of a file system
		}
		score, place := 0, Nowhere
		switch {
		case same && here:
			score, place = 13, AtHome
		case same:
			score, place = 12, Moved
		case here && (h.DirID == "" || id == ""):
			score, place = 5, AtHome
		case here:
			score, place = 1, Replaced
		default:
			continue
		}
		if !h.Kept {
			score += 2
		}
		switch {
		case score > top || score == top && h.Used.After(best.Used):
			best, top = Found{Home: h, Place: place, At: dir}, score
		case score == top && h.Used.Equal(best.Used):
			best.Rival = append(best.Rival, h.Name)
		}
	}
	return best
}
