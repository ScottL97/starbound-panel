package celestial

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"time"
)

// Body is one visitable celestial body of a system: a planet or a moon.
type Body struct {
	// Name is the display name as the game shows it, colour codes stripped.
	Name string `json:"name"`
	// Type is the world type, e.g. "Terrestrial" or "GasGiant".
	Type string `json:"type,omitempty"`
	// Size is the world size, e.g. "small" or "mega".
	Size string `json:"size,omitempty"`
	// Biome is the first terrestrial biome, e.g. "forest" or "moon".
	Biome string `json:"biome,omitempty"`
	// Moon reports whether this body orbits a planet.
	Moon bool `json:"moon,omitempty"`
	// Planet is the 1-based planet index, matching the celestial coordinate.
	Planet int `json:"planet"`
	// MoonIndex is the 1-based moon index within Planet (0 for a planet).
	MoonIndex int `json:"moonIndex,omitempty"`
}

// Starbound packet ids used by the tiny query client below.
const (
	packetProtocolRequest    = 0
	packetProtocolResponse   = 1
	packetConnectSuccess     = 3
	packetHandshakeChallenge = 5
	packetCelestialResponse  = 8
	packetClientConnect      = 13
	packetHandshakeResponse  = 15
	packetCelestialRequest   = 19
	packetWorldStart         = 21
	packetWorldStartAck      = 48
	packetStepUpdate         = 61

	protocolVersion = 747
)

// Client performs short, read-only celestial queries against a server.
type Client struct {
	Host    string
	Port    int
	Name    string
	Timeout time.Duration
}

// FetchSystems asks the server for the bodies of each system over one
// connection. Systems the server does not answer within the timeout are simply
// missing from the result.
func (c Client) FetchSystems(systems [][3]int32) (map[[3]int32][]Body, error) {
	if len(systems) == 0 {
		return map[[3]int32][]Body{}, nil
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	addr := net.JoinHostPort(c.Host, fmt.Sprint(c.Port))
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	name := c.Name
	if name == "" {
		name = "PanelQuery"
	}

	br := bufio.NewReader(conn)
	send := func(ptype byte, payload []byte) error {
		_, err := conn.Write(frameBytes(ptype, payload))
		return err
	}

	if err := send(packetProtocolRequest, u32(protocolVersion)); err != nil {
		return nil, err
	}

	out := make(map[[3]int32][]Body, len(systems))
	pending := make(map[[3]int32]bool, len(systems))
	for _, s := range systems {
		pending[s] = true
	}
	sent := false

	for len(pending) > 0 {
		ptype, payload, err := readFrame(br)
		if err != nil {
			if len(out) > 0 {
				break // partial success
			}
			return nil, err
		}
		switch ptype {
		case packetProtocolResponse:
			if err := send(packetClientConnect, connectPayload(name)); err != nil {
				return nil, err
			}
		case packetHandshakeChallenge:
			// Anonymous login: reply with an empty challenge hash.
			if err := send(packetHandshakeResponse, bytesPayload(nil)); err != nil {
				return nil, err
			}
		case packetConnectSuccess:
			// Celestial data does not require entering a world, and asking now
			// avoids spawning a throwaway ship world for the query client.
			if !sent {
				for _, sys := range systems {
					if err := send(packetCelestialRequest, requestPayload(sys)); err != nil {
						return nil, err
					}
				}
				sent = true
			}
		case packetWorldStart:
			if err := send(packetWorldStartAck, []byte{0}); err != nil {
				return nil, err
			}
		case packetCelestialResponse:
			coord, body, ok := splitResponse(payload)
			if !ok {
				continue
			}
			out[coord] = ParseSystem(body)
			delete(pending, coord)
		}
	}
	return out, nil
}

// ---- wire helpers -------------------------------------------------------

func u32(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

// frameBytes builds "<type><signed vlq length><payload>".
func frameBytes(ptype byte, payload []byte) []byte {
	out := []byte{ptype}
	out = append(out, signedVLQ(len(payload))...)
	return append(out, payload...)
}

// signedVLQ zigzag-encodes n and writes it as Starbound's big-endian base-128.
func signedVLQ(n int) []byte {
	var v uint64
	if n < 0 {
		v = (uint64(-(n + 1)) << 1) | 1
	} else {
		v = uint64(n) << 1
	}
	return vlq(v)
}

// readVLQFrom reads Starbound's big-endian base-128 integer.
func readVLQFrom(r *bufio.Reader) (uint64, error) {
	var out uint64
	for {
		c, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		out = (out << 7) | uint64(c&0x7f)
		if c&0x80 == 0 {
			return out, nil
		}
		if out > 1<<49 {
			return 0, errors.New("vlq too long")
		}
	}
}

func readFrame(r *bufio.Reader) (byte, []byte, error) {
	ptype, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	x, err := readVLQFrom(r)
	if err != nil {
		return 0, nil, err
	}
	signed := -int64(x>>1) - 1
	if x&1 == 0 {
		signed = int64(x >> 1)
	}
	compressed := signed < 0
	length := signed
	if compressed {
		length = -signed
	}
	if length < 0 || length > 16<<20 {
		return 0, nil, errors.New("bad frame length")
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if compressed {
		zr, err := zlib.NewReader(bytes.NewReader(payload))
		if err != nil {
			return 0, nil, err
		}
		defer zr.Close()
		raw, err := io.ReadAll(zr)
		if err != nil {
			return 0, nil, err
		}
		payload = raw
	}
	return ptype, payload, nil
}

func bytesPayload(b []byte) []byte {
	return append(vlq(uint64(len(b))), b...)
}

// vlq writes v as big-endian base-128, most significant group first.
func vlq(v uint64) []byte {
	groups := []byte{byte(v & 0x7f)}
	v >>= 7
	for v != 0 {
		groups = append(groups, byte(v&0x7f))
		v >>= 7
	}
	out := make([]byte, 0, len(groups))
	for i := len(groups) - 1; i > 0; i-- {
		out = append(out, groups[i]|0x80)
	}
	return append(out, groups[0])
}

func strPayload(s string) []byte {
	return append(vlq(uint64(len(s))), s...)
}

// queryUUID is the fixed client identity used by every query. Reusing it means
// the server keeps one throwaway ship world for the panel instead of creating a
// new one on every query.
var queryUUID = [16]byte{'p', 'a', 'n', 'e', 'l', '-', 'q', 'u', 'e', 'r', 'y', 0, 0, 0, 0, 1}

func connectPayload(name string) []byte {
	var b bytes.Buffer
	b.Write(vlq(0)) // assetsDigest
	b.WriteByte(1)  // allowAssetsMismatch
	b.Write(queryUUID[:])
	b.Write(strPayload(name))
	b.Write(strPayload("human"))
	b.Write(vlq(0)) // shipChunks
	b.Write(u32(0)) // shipLevel
	b.Write(u32(0)) // maxFuel
	b.Write(u32(0)) // crewSize
	b.Write(u32(math.Float32bits(0)))
	b.Write(u32(math.Float32bits(0)))
	b.Write(vlq(0))         // capabilities
	b.WriteByte(1)          // introComplete
	b.Write(strPayload("")) // account (anonymous)
	return b.Bytes()
}

func requestPayload(system [3]int32) []byte {
	var b bytes.Buffer
	b.Write(vlq(1)) // one request
	b.WriteByte(2)  // tag 2 = Vec3I system location
	for _, v := range system {
		b.Write(u32(uint32(v)))
	}
	return b.Bytes()
}

// splitResponse peels the echoed request off a CelestialResponse and returns the
// system coordinate plus the body bytes.
func splitResponse(payload []byte) ([3]int32, []byte, bool) {
	var zero [3]int32
	if len(payload) < 2 {
		return zero, nil, false
	}
	tag := payload[1]
	switch tag {
	case 1: // Vec2I chunk echo
		if len(payload) < 2+8 {
			return zero, nil, false
		}
		return zero, payload[2+8:], false // chunk responses are ignored here
	case 2: // Vec3I system echo
		if len(payload) < 2+12 {
			return zero, nil, false
		}
		coord := [3]int32{
			int32(binary.BigEndian.Uint32(payload[2:])),
			int32(binary.BigEndian.Uint32(payload[6:])),
			int32(binary.BigEndian.Uint32(payload[10:])),
		}
		return coord, payload[2+12:], true
	}
	return zero, nil, false
}

// ---- body parsing -------------------------------------------------------

// ParseSystem extracts the planets and moons of one system from the body of a
// system CelestialResponse.
//
// The payload is Starbound's native binary, not JSON: each body stores its
// display name as a native string followed by its parameter object. Body names
// are the only printable strings carrying colour codes ("^green;"), which is
// what this function keys on, then reads the neighbouring worldType / worldSize
// / terrestrialType fields from that body's slice of the payload.
func ParseSystem(body []byte) []Body {
	type nameRef struct {
		pos  int
		name string
	}
	var names []nameRef
	for _, r := range printableRuns(body) {
		clean := cleanBodyName(r.text)
		if clean == "" {
			continue
		}
		names = append(names, nameRef{pos: r.pos, name: StripColors(clean)})
	}
	if len(names) == 0 {
		return nil
	}

	var out []Body
	planet, moon := 0, 0
	for i, ref := range names {
		end := len(body)
		if i+1 < len(names) {
			end = names[i+1].pos
		}
		seg := body[ref.pos:end]
		if !bytes.Contains(seg, []byte("worldType")) {
			continue // a star, not a planet/moon
		}
		b := Body{
			Name:  strings.TrimSpace(ref.name),
			Type:  firstValue(seg, "worldType"),
			Size:  firstValue(seg, "worldSize"),
			Biome: firstValue(seg, "terrestrialType"),
			Moon:  strings.Contains(ref.name, " - "),
		}
		if b.Moon {
			moon++
			b.Planet, b.MoonIndex = planet, moon
		} else {
			planet++
			moon = 0
			b.Planet = planet
		}
		if b.Name != "" {
			out = append(out, b)
		}
	}
	return out
}

type run struct {
	pos  int
	text string
}

func printableRuns(b []byte) []run {
	var out []run
	start := -1
	for i := 0; i <= len(b); i++ {
		printable := i < len(b) && b[i] >= 32 && b[i] < 127
		if printable && start < 0 {
			start = i
		}
		if !printable && start >= 0 {
			if i-start >= 4 {
				out = append(out, run{pos: start, text: string(b[start:i])})
			}
			start = -1
		}
	}
	return out
}

// cleanBodyName turns a raw run into a body name. It finds the first
// "Capital + lowercase" start (which skips binary junk glued to the front) and
// keeps everything up to the end of the colour codes.
func cleanBodyName(raw string) string {
	if !strings.Contains(raw, "^") {
		return ""
	}
	start := -1
	for i := 0; i+2 < len(raw); i++ {
		// A name starts with an upper-case letter followed by at least two
		// lower-case ones; that skips binary junk like "Zg9" glued to the front.
		if raw[i] >= 'A' && raw[i] <= 'Z' && raw[i+1] >= 'a' && raw[i+1] <= 'z' && raw[i+2] >= 'a' && raw[i+2] <= 'z' {
			start = i
			break
		}
	}
	if start < 0 {
		return ""
	}
	s := raw[start:]
	// Cut trailing junk after the last colour reset.
	if i := strings.LastIndex(s, "^white;"); i >= 0 {
		s = s[:i+len("^white;")]
	} else if i := strings.LastIndex(s, "^"); i > 0 {
		s = s[:i]
	}
	if len(s) < 3 || !strings.Contains(s, " ") {
		return ""
	}
	return s
}

// stripColors removes Starbound colour codes ("^green;", "^reset;").
func StripColors(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '^' {
			j := i + 1
			for j < len(s) && s[j] != ';' {
				j++
			}
			if j < len(s) {
				i = j
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func findAll(b []byte, key []byte) []int {
	var out []int
	pos := 0
	for {
		k := bytes.Index(b[pos:], key)
		if k < 0 {
			return out
		}
		out = append(out, pos+k)
		pos += k + 1
	}
}

// firstValue reads the string (or first array element) that follows key.
func firstValue(seg []byte, key string) string {
	k := bytes.Index(seg, []byte(key))
	if k < 0 {
		return ""
	}
	return valueAt(seg, k+len(key))
}

func valueAt(b []byte, p int) string {
	if p >= len(b) {
		return ""
	}
	switch b[p] {
	case 0x05: // string
		if p+2 > len(b) {
			return ""
		}
		n := int(b[p+1])
		if n == 0 || p+2+n > len(b) {
			return ""
		}
		s := b[p+2 : p+2+n]
		if !isPrintable(s) {
			return ""
		}
		return string(s)
	case 0x06: // array: count then first string
		if p+2 > len(b) || b[p+1] == 0 {
			return ""
		}
		return valueAt(b, p+2)
	}
	return ""
}

func isPrintable(b []byte) bool {
	for _, c := range b {
		if c < 32 || c >= 127 {
			return false
		}
	}
	return len(b) > 0
}
