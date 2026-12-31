package den

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
	"github.com/lukaszkli/stackden/internal/gitinfo"
)

// Home is the directory a den, or the data of a removed one, belongs to.
type Home struct {
	Name  string
	Dir   string
	DirID string // see api.LastingID; empty if unknown
	Tree  string // see TreeID; empty if Dir is not a folder of a checkout
	Used  time.Time
	Kept  bool // the den is removed and only its data is left
}

// TreeID identifies a folder by the git checkout it is in and its path there. Its own
// identity does not last, because git deletes folders and makes them again when it
// switches branches. It is empty for other directories.
func TreeID(dir string) string {
	r, ok := gitinfo.Find(dir)
	if !ok || r.Dir == dir || ExposesHome(r.Dir) {
		return ""
	}
	id := api.LastingID(r.Dir)
	if id == "" {
		return ""
	}
	return id + strings.TrimPrefix(dir, r.Dir)
}

// Missing reports whether nothing is at the path of the directory now.
func (h Home) Missing() bool {
	_, err := os.Stat(h.Dir)
	return errors.Is(err, os.ErrNotExist)
}

// Away reports whether nothing or another directory is at that path now.
func (h Home) Away() bool {
	// The path was free of links when it was noted. If it is not any more, the
	// directory was moved and a link left in its place.
	real, err := filepath.EvalSymlinks(h.Dir)
	return h.Missing() || err == nil && real != h.Dir || h.changed() && (h.Tree == "" || h.Tree != TreeID(h.Dir))
}

// Remade reports whether git has made the folder again. Containers that mount
// something from it still have the deleted one.
func (h Home) Remade() bool { return h.changed() && !h.Away() }

func (h Home) changed() bool {
	now := api.LastingID(h.Dir)
	return h.DirID != "" && now != "" && now != h.DirID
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
// path: after `mv shop old; mv new shop`, the den of new belongs to shop. Of two that
// fit in the same way, a den goes before kept data, and then the one used last.
func locateAt(homes []Home, dir string) (best Found) {
	id, tree, top := api.LastingID(dir), TreeID(dir), 0
	for _, h := range homes {
		here, same, sameTree := h.Dir == dir, id != "" && h.DirID == id, tree != "" && h.Tree == tree
		if (same || sameTree) && !here && !h.Away() {
			continue // one directory with two paths, or a snapshot of a file system
		}
		fit, place := 0, Nowhere
		switch {
		case same && here:
			fit, place = 6, AtHome
		case same:
			fit, place = 5, Moved
		case sameTree && here:
			fit, place = 4, AtHome
		case sameTree:
			fit, place = 3, Moved
		case here && (h.DirID == "" || id == ""):
			fit, place = 2, AtHome
		case here:
			fit, place = 1, Replaced
		default:
			continue
		}
		fit *= 2
		if !h.Kept {
			fit++
		}
		switch {
		case fit > top || fit == top && h.Used.After(best.Used):
			best, top = Found{Home: h, Place: place, At: dir}, fit
		case fit == top && h.Used.Equal(best.Used):
			best.Rival = append(best.Rival, h.Name)
		}
	}
	return best
}
