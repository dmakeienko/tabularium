// Package source defines where endpoint candidates come from.
package source

import (
	"context"
	"time"
)

// Record types a source may return. Other types are dropped by the sources.
const (
	TypeA     = "A"
	TypeAAAA  = "AAAA"
	TypeCNAME = "CNAME"
	TypeTXT   = "TXT"
)

// Record is a raw DNS item: all values of one type for one name.
type Record struct {
	Zone    string // zone name, lower case, no trailing dot
	Name    string // fully qualified name, lower case, no trailing dot
	Type    string
	Values  []string
	Created time.Time // zero when the source has no timestamp
	Changed time.Time // zero when the source has no timestamp
}

// Tombstone says that a name was deleted at a known time.
type Tombstone struct {
	Zone string
	Name string
	At   time.Time
}

// Zone is the outcome of reading one zone. A non-nil Err means the zone could
// not be read in full; its other fields must then be ignored.
type Zone struct {
	Name       string
	Records    []Record
	Tombstones []Tombstone
	Err        error
}

// Result is the outcome of one read of a source.
type Result struct {
	Zones []Zone
	// Complete is true when the list of zones itself is trustworthy, so a
	// zone that is missing from Zones really is gone (or excluded).
	Complete bool
}

// Source lists the DNS records of its zones.
type Source interface {
	Name() string
	Kind() string
	// Read lists all zones. It returns an error only when nothing could be
	// read at all; a zone that fails carries its own Err.
	Read(ctx context.Context) (Result, error)
}
