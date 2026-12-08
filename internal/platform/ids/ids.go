package ids

import (
	"crypto/rand"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

// ID is a UUID. New makes version 7 ids, which start with the time in milliseconds, so ids made
// later sort after ids made earlier and indexes on them stay compact.
type ID [16]byte

// New returns a new version 7 id for the current time.
func New() ID { return NewAt(time.Now()) }

// NewAt returns a new version 7 id for the time t.
func NewAt(t time.Time) ID {
	var id ID
	binary.BigEndian.PutUint64(id[:8], uint64(t.UnixMilli())<<16) // 48-bit time in the first 6 bytes
	if _, err := rand.Read(id[6:]); err != nil {
		panic(fmt.Sprintf("ids: no randomness: %v", err))
	}
	id[6] = id[6]&0x0f | 0x70 // version 7
	id[8] = id[8]&0x3f | 0x80 // variant 10
	return id
}

// IsZero reports whether the id is all zeros, which no real id is.
func (id ID) IsZero() bool { return id == ID{} }

// Time is the creation time stored in a version 7 id, to the millisecond.
func (id ID) Time() time.Time {
	ms := binary.BigEndian.Uint64(append([]byte{0, 0}, id[:6]...))
	return time.UnixMilli(int64(ms)).UTC()
}

const hexDigits = "0123456789abcdef"

// String is the usual 36-character form, lower case.
func (id ID) String() string {
	var b [36]byte
	j := 0
	for i, c := range id {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			b[j] = '-'
			j++
		}
		b[j], b[j+1] = hexDigits[c>>4], hexDigits[c&0x0f]
		j += 2
	}
	return string(b[:])
}

// Parse reads the 36-character form, in either case.
func Parse(s string) (ID, error) {
	var id ID
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return id, fmt.Errorf("ids: %q is not a uuid", s)
	}
	j := 0
	for i := 0; i < 36; {
		if s[i] == '-' {
			i++
			continue
		}
		hi, ok1 := unhex(s[i])
		lo, ok2 := unhex(s[i+1])
		if !ok1 || !ok2 {
			return ID{}, fmt.Errorf("ids: %q is not a uuid", s)
		}
		id[j] = hi<<4 | lo
		j++
		i += 2
	}
	return id, nil
}

// MustParse is Parse for constants in tests and fixtures; it panics on a bad id.
func MustParse(s string) ID {
	id, err := Parse(s)
	if err != nil {
		panic(err)
	}
	return id
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// MarshalText and UnmarshalText make ids appear as strings in JSON.
func (id ID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }

func (id *ID) UnmarshalText(b []byte) (err error) {
	*id, err = Parse(string(b))
	return err
}

// Value and Scan let ids be query arguments and scan targets (a uuid column).
func (id ID) Value() (driver.Value, error) { return id.String(), nil }

func (id *ID) Scan(src any) error {
	switch v := src.(type) {
	case string:
		parsed, err := Parse(v)
		*id = parsed
		return err
	case []byte:
		if len(v) == 16 {
			copy(id[:], v)
			return nil
		}
		parsed, err := Parse(string(v))
		*id = parsed
		return err
	case [16]byte:
		*id = v
		return nil
	case nil:
		return errors.New("ids: cannot scan NULL into an ID; use *ID")
	}
	return fmt.Errorf("ids: cannot scan %T into an ID", src)
}
