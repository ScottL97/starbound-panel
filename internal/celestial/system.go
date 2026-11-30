// Package celestial reads the placed objects out of a Starbound ".system" save
// file.
//
// A .system file is a versioned JSON document ("SBVJ01") whose keys are stored
// as length-prefixed strings and whose string values are stored as a 0x05 tag
// followed by a length-prefixed string. The full value encoding is not needed
// here: the panel only wants the object list, so this package locates the exact
// key/value pairs it needs instead of decoding the whole tree.
//
// Layout observed in real saves (see testdata):
//
//	... 06 04 name        05 0a outlawmine        (object type name)
//	... 0b displayName    05 07 GGK-576           (optional pretty name)
//
// Each object is "name", then "spawnTime", then "parameters"; a displayName
// therefore belongs to the object whose name came before it.
package celestial

import (
	"os"
	"regexp"
	"sync"
	"time"
)

// SystemObject is one placed celestial object: a space station, an anomaly, a
// ship, a dungeon entrance.
type SystemObject struct {
	// Name is the object's type name, e.g. "spacestation_electronics".
	Name string `json:"name"`
	// Display is the human readable name when the save carries one.
	Display string `json:"display,omitempty"`
}

const (
	stringTag = 0x05
)

var nameRE = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// ExtractObjects returns the placed objects of a decoded .system save.
func ExtractObjects(b []byte) []SystemObject {
	out := []SystemObject{}
	// cur indexes the object that a following displayName belongs to.
	cur := -1
	for i := 0; i < len(b); i++ {
		// Keys are stored as a length byte followed by the ASCII key. Requiring
		// the exact length keeps "displayName" from matching "name".
		if b[i] == 4 && i+5 <= len(b) && string(b[i+1:i+5]) == "name" {
			if s, next, ok := readStringValue(b, i+5); ok {
				out = append(out, SystemObject{Name: s})
				cur = len(out) - 1
				i = next - 1
				continue
			}
		}
		if b[i] == 11 && i+12 <= len(b) && string(b[i+1:i+12]) == "displayName" {
			if s, next, ok := readStringValue(b, i+12); ok {
				if cur >= 0 && out[cur].Display == "" {
					out[cur].Display = s
					i = next - 1
					continue
				}
				// A displayName before any name (the system itself) is kept as
				// its own entry so it can be shown.
				out = append(out, SystemObject{Display: s})
				cur = len(out) - 1
				i = next - 1
				continue
			}
		}
	}
	// Drop entries that ended up with nothing useful.
	clean := out[:0]
	for _, o := range out {
		if o.Name == "" && o.Display == "" {
			continue
		}
		if o.Name != "" && !nameRE.MatchString(o.Name) {
			continue
		}
		clean = append(clean, o)
	}
	return clean
}

// readStringValue reads "<0x05><vlq len><bytes>" at offset i.
func readStringValue(b []byte, i int) (string, int, bool) {
	if i >= len(b) || b[i] != stringTag {
		return "", i, false
	}
	i++
	n, next, ok := readVLQ(b, i)
	if !ok || n <= 0 || n > 128 || next+n > len(b) {
		return "", i, false
	}
	s := string(b[next : next+n])
	return s, next + n, true
}

func readVLQ(b []byte, i int) (int, int, bool) {
	out := 0
	shift := 0
	for {
		if i >= len(b) || shift > 28 {
			return 0, i, false
		}
		c := b[i]
		i++
		out |= int(c&0x7f) << shift
		if c&0x80 == 0 {
			return out, i, true
		}
		shift += 7
	}
}

type cacheEntry struct {
	size    int64
	mod     time.Time
	objects []SystemObject
}

var (
	cacheMu sync.Mutex
	cache   = map[string]cacheEntry{}
)

// ReadSystemObjects extracts the placed objects of a .system save file.
//
// Results are cached per file so the panel can call this on every /api/worlds
// poll without re-reading the universe directory.
func ReadSystemObjects(path string) ([]SystemObject, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	cacheMu.Lock()
	if e, ok := cache[path]; ok && e.size == fi.Size() && e.mod.Equal(fi.ModTime()) {
		cacheMu.Unlock()
		return e.objects, nil
	}
	cacheMu.Unlock()

	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	objs := ExtractObjects(b)

	cacheMu.Lock()
	cache[path] = cacheEntry{size: fi.Size(), mod: fi.ModTime(), objects: objs}
	cacheMu.Unlock()
	return objs, nil
}
