package server

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ScottL97/starbound-panel/internal/celestial"
)

// planetCache keeps per-system body lists (planet/moon names, types, biomes)
// fetched from the running server. Celestial data changes very rarely, so a
// several-minute TTL is plenty and keeps the panel from reconnecting often.
type planetCache struct {
	ttl time.Duration

	mu       sync.Mutex
	data     map[[3]int32]cachedPlanets
	inflight map[[3]int32]bool

	// sem serialises queries: each one opens a short client connection.
	sem chan struct{}
}

type cachedPlanets struct {
	bodies []celestial.Body
	at     time.Time
}

func newPlanetCache(ttl time.Duration) *planetCache {
	return &planetCache{
		ttl:      ttl,
		data:     map[[3]int32]cachedPlanets{},
		inflight: map[[3]int32]bool{},
		sem:      make(chan struct{}, 1),
	}
}

// get returns a cached body list when it is still fresh.
func (c *planetCache) get(key [3]int32) ([]celestial.Body, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.data[key]
	if !ok || time.Since(entry.at) > c.ttl {
		return nil, false
	}
	return entry.bodies, true
}

// begin claims the right to fetch a key, returning false if it is already
// being fetched.
func (c *planetCache) begin(key [3]int32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight[key] {
		return false
	}
	c.inflight[key] = true
	return true
}

func (c *planetCache) finish(key [3]int32, bodies []celestial.Body, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.inflight, key)
	if ok {
		c.data[key] = cachedPlanets{bodies: bodies, at: time.Now()}
	}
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
