package db

import (
	"database/sql/driver"
	"fmt"
	"time"
)

// timeLayout matches Python's datetime.isoformat() for UTC values, which is
// what every timestamp the application wrote before the Go port looks like.
// Several queries compare timestamps as strings, so old and new rows must sort
// together: never write a timestamp in any other format.
const timeLayout = "2006-01-02T15:04:05.000000-07:00"

var readLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999", // SQLite CURRENT_TIMESTAMP
	"2006-01-02",
	// Never written by the application, but a hand-edited row should not lock its
	// user out.
	"2006-01-02 15:04:05.999999999 UTC",
	"2006-01-02 15:04:05.999999999Z",
	"2006-01-02 15:04:05.999999999-0700",
	"2006-01-02T15:04:05.999999999-0700",
	"2006-01-02 15:04",
	"2006-01-02T15:04",
}

// Stamp formats t for storage or for comparison against a stored timestamp.
func Stamp(t time.Time) string { return t.UTC().Format(timeLayout) }

// Now is the current time formatted for storage.
func Now() string { return Stamp(time.Now()) }

// ParseTime reads any timestamp format found in the database. Values without a
// zone are UTC.
func ParseTime(s string) (time.Time, error) {
	for _, layout := range readLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognised timestamp %q", s)
}

// Time scans a nullable TIMESTAMP column. The zero value means NULL. Always
// scan TIMESTAMP columns into this rather than a string: the driver converts
// some, but not all, stored formats to time.Time by itself.
type Time struct{ time.Time }

// Valid reports whether the column was non-NULL.
func (t Time) Valid() bool { return !t.IsZero() }

// Scan implements sql.Scanner.
func (t *Time) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		t.Time = time.Time{}
	case time.Time:
		t.Time = v.UTC()
	case int64: // seconds since 1970
		t.Time = time.Unix(v, 0).UTC()
	case string:
		return t.parse(v)
	case []byte:
		return t.parse(string(v))
	default:
		return fmt.Errorf("cannot scan %T into db.Time", src)
	}
	return nil
}

func (t *Time) parse(s string) error {
	if s == "" {
		t.Time = time.Time{}
		return nil
	}
	parsed, err := ParseTime(s)
	t.Time = parsed
	return err
}

// Value implements driver.Valuer.
func (t Time) Value() (driver.Value, error) {
	if t.IsZero() {
		return nil, nil
	}
	return Stamp(t.Time), nil
}
