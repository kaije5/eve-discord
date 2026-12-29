// Package id defines identifiers. Hex ids (workspace, reservation) are distinct types so one
// cannot be passed for the other. Wide numeric ids travel as JSON text: they exceed the
// browser's safe integer range.
package id

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"sync"
)

var (
	ErrOverflow           = errors.New("id: does not fit in a signed 64-bit database integer")
	ErrNegative           = errors.New("id: database id is negative")
	ErrInvalidWorkspace   = errors.New("id: workspace id must be 32 lowercase hexadecimal characters")
	ErrInvalidReservation = errors.New("id: reservation id must be 32 lowercase hexadecimal characters")
	ErrInvalidGrant       = errors.New("id: grant id must be 32 lowercase hexadecimal characters")
	ErrInvalidNumber      = errors.New("id: not a decimal id string")
)

const hexLen = 32

func validHex(s string) bool {
	if len(s) != hexLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Workspace owns a player's private data: 128 random bits. An identifier, not a credential.
type Workspace struct{ s string }

// ParseWorkspace accepts exactly 32 lowercase hex characters.
func ParseWorkspace(s string) (Workspace, error) {
	if !validHex(s) {
		return Workspace{}, ErrInvalidWorkspace
	}
	return Workspace{s}, nil
}

func (w Workspace) String() string { return w.s }
func (w Workspace) IsZero() bool   { return w.s == "" }

func (w Workspace) MarshalText() ([]byte, error) { return []byte(w.s), nil }
func (w *Workspace) UnmarshalText(b []byte) error {
	v, err := ParseWorkspace(string(b))
	*w = v
	return err
}

// Reservation names one stock hold. It grants nothing; every use is authorised per workspace.
type Reservation struct{ s string }

func ParseReservation(s string) (Reservation, error) {
	if !validHex(s) {
		return Reservation{}, ErrInvalidReservation
	}
	return Reservation{s}, nil
}

func (r Reservation) String() string { return r.s }
func (r Reservation) IsZero() bool   { return r.s == "" }

func (r Reservation) MarshalText() ([]byte, error) { return []byte(r.s), nil }
func (r *Reservation) UnmarshalText(b []byte) error {
	v, err := ParseReservation(string(b))
	*r = v
	return err
}

// Grant names one retained permission of a character. It grants nothing; every use is authorised
// against the actor's workspace.
type Grant struct{ s string }

func ParseGrant(s string) (Grant, error) {
	if !validHex(s) {
		return Grant{}, ErrInvalidGrant
	}
	return Grant{s}, nil
}

func (g Grant) String() string { return g.s }
func (g Grant) IsZero() bool   { return g.s == "" }

func (g Grant) MarshalText() ([]byte, error) { return []byte(g.s), nil }
func (g *Grant) UnmarshalText(b []byte) error {
	v, err := ParseGrant(string(b))
	*g = v
	return err
}

// Character is an EVE character id; DiscordUser a Discord snowflake. Both are unsigned 64-bit
// but stored in PostgreSQL BIGINT.
type Character struct{ v uint64 }
type DiscordUser struct{ v uint64 }

func NewCharacter(v uint64) Character     { return Character{v} }
func NewDiscordUser(v uint64) DiscordUser { return DiscordUser{v} }

func (c Character) Get() uint64   { return c.v }
func (u DiscordUser) Get() uint64 { return u.v }

func toDB(v uint64) (int64, error) {
	if v > math.MaxInt64 {
		return 0, ErrOverflow
	}
	return int64(v), nil
}

func fromDB(v int64) (uint64, error) {
	if v < 0 {
		return 0, ErrNegative
	}
	return uint64(v), nil
}

func (c Character) ToDB() (int64, error)   { return toDB(c.v) }
func (u DiscordUser) ToDB() (int64, error) { return toDB(u.v) }

func CharacterFromDB(v int64) (Character, error) {
	n, err := fromDB(v)
	return Character{n}, err
}

func DiscordUserFromDB(v int64) (DiscordUser, error) {
	n, err := fromDB(v)
	return DiscordUser{n}, err
}

func parseWide(raw []byte) (uint64, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, ErrInvalidNumber
	}
	if s == "" || s[0] == '+' || s[0] == '-' {
		return 0, ErrInvalidNumber
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, ErrInvalidNumber
	}
	return n, nil
}

func wide(v uint64) []byte { return []byte(`"` + strconv.FormatUint(v, 10) + `"`) }

func (c Character) MarshalJSON() ([]byte, error) { return wide(c.v), nil }
func (c *Character) UnmarshalJSON(b []byte) error {
	n, err := parseWide(b)
	if err != nil {
		return err
	}
	c.v = n
	return nil
}

func (u DiscordUser) MarshalJSON() ([]byte, error) { return wide(u.v), nil }
func (u *DiscordUser) UnmarshalJSON(b []byte) error {
	n, err := parseWide(b)
	if err != nil {
		return err
	}
	u.v = n
	return nil
}

// Region and Type are EVE region and item type ids (32-bit, safe in JSON numbers).
type Region uint32
type Type uint32

// Generator produces 128-bit hex ids. Production uses Random; tests and the comparison runner
// use a seeded Sequence so ids are reproducible or mappable.
type Generator interface{ Hex() string }

// Random draws from the operating system's CSPRNG.
type Random struct{}

func (Random) Hex() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing means the platform cannot provide randomness at all.
		panic("id: operating system randomness unavailable: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// Sequence is a deterministic Generator: SHA-256(seed || counter), truncated. Not for production.
type Sequence struct {
	mu   sync.Mutex
	seed string
	n    uint64
}

func NewSequence(seed string) *Sequence { return &Sequence{seed: seed} }

func (s *Sequence) Hex() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c [8]byte
	binary.BigEndian.PutUint64(c[:], s.n)
	s.n++
	sum := sha256.Sum256(append([]byte(s.seed), c[:]...))
	return hex.EncodeToString(sum[:16])
}
