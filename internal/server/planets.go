package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ScottL97/starbound-panel/internal/celestial"
)

// planetCache keeps per-system body lists (planet/moon names, types, biomes).
//
// Celestial data for a given universe never changes, so results are persisted to
// disk: each system is queried once and then served from the file forever. That
// keeps the panel from opening new game connections (which the server announces
// in chat) on every page load or after every restart.
type planetCache struct {
	path string

	mu       sync.Mutex
	data     map[[3]int32]cachedPlanets
	inflight map[[3]int32]bool
	failedAt map[[3]int32]time.Time
	lastAt   time.Time

	// sem serialises queries: each one talks to the game server.
	sem chan struct{}
}

type cachedPlanets struct {
	Bodies []celestial.Body `json:"bodies"`
	At     int64            `json:"at"`
}

type diskPlanets struct {
	Systems map[string]cachedPlanets `json:"systems"`
}

func newPlanetCache(stateDir string) *planetCache {
	c := &planetCache{
		path:     filepath.Join(stateDir, "planets.json"),
		data:     map[[3]int32]cachedPlanets{},
		inflight: map[[3]int32]bool{},
		failedAt: map[[3]int32]time.Time{},
		sem:      make(chan struct{}, 1),
	}
	c.load()
	return c
}

func systemKeyText(key [3]int32) string {
	return strconv.Itoa(int(key[0])) + ":" + strconv.Itoa(int(key[1])) + ":" + strconv.Itoa(int(key[2]))
}

func (c *planetCache) load() {
	b, err := os.ReadFile(c.path)
	if err != nil {
		return
	}
	var d diskPlanets
	if err := json.Unmarshal(b, &d); err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range d.Systems {
		if key, ok := systemKey(k); ok {
			c.data[key] = v
		}
	}
}

func (c *planetCache) saveLocked() {
	d := diskPlanets{Systems: make(map[string]cachedPlanets, len(c.data))}
	for k, v := range c.data {
		d.Systems[systemKeyText(k)] = v
	}
	b, err := json.Marshal(d)
	if err != nil {
		return
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, c.path)
}

// get returns cached bodies for a system. Cached data never expires.
func (c *planetCache) get(key [3]int32) ([]celestial.Body, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.data[key]
	if !ok {
		return nil, false
	}
	return entry.Bodies, true
}

// begin claims the right to fetch a key, skipping keys that are already being
// fetched or that failed recently.
func (c *planetCache) begin(key [3]int32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight[key] {
		return false
	}
	if at, ok := c.failedAt[key]; ok && time.Since(at) < 10*time.Minute {
		return false
	}
	// At most one query every 3s, so a fresh save does not look like a flood of
	// clients joining the server.
	if time.Since(c.lastAt) < 3*time.Second {
		return false
	}
	c.lastAt = time.Now()
	c.inflight[key] = true
	return true
}

func (c *planetCache) finish(key [3]int32, bodies []celestial.Body, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.inflight, key)
	if !ok || len(bodies) == 0 {
		c.failedAt[key] = time.Now()
		return
	}
	delete(c.failedAt, key)
	c.data[key] = cachedPlanets{Bodies: bodies, At: time.Now().Unix()}
	c.saveLocked()
}

// systemKey turns a "x:y:z" system coordinate into the tuple used for queries.
func systemKey(coord string) ([3]int32, bool) {
	parts := strings.Split(coord, ":")
	if len(parts) < 3 {
		return [3]int32{}, false
	}
	var out [3]int32
	for i := 0; i < 3; i++ {
		n, err := strconv.ParseInt(parts[i], 10, 32)
		if err != nil {
			return [3]int32{}, false
		}
		out[i] = int32(n)
	}
	return out, true
}
