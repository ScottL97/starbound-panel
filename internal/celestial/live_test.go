package celestial

import (
	"os"
	"testing"
	"time"
)

// TestLiveFetch is an opt-in integration test against a real server:
//
//	SB_LIVE=1 SB_HOST=192.168.3.67 SB_PORT=21025 go test ./internal/celestial -run TestLiveFetch -v
func TestLiveFetch(t *testing.T) {
	if os.Getenv("SB_LIVE") == "" {
		t.Skip("set SB_LIVE=1 to run against a live server")
	}
	host := os.Getenv("SB_HOST")
	port := 21025
	c := Client{Host: host, Port: port, Name: "PanelQuery", Timeout: 25 * time.Second}
	res, err := c.FetchSystems([][3]int32{{824585749, 776026749, 76307464}})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	bodies := res[[3]int32{824585749, 776026749, 76307464}]
	if len(bodies) < 5 {
		t.Fatalf("expected planets, got %d: %+v", len(bodies), bodies)
	}
	for _, b := range bodies {
		t.Logf("%-40s type=%-12s size=%-8s biome=%s", b.Name, b.Type, b.Size, b.Biome)
	}
}
