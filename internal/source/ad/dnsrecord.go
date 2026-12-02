// Package ad reads AD-integrated DNS zones over LDAPS.
package ad

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
)

// DNS record types of the MS-DNSP dnsRecord attribute that we care about.
const (
	typeTombstone uint16 = 0
	typeA         uint16 = 1
	typeCNAME     uint16 = 5
	typeTXT       uint16 = 16
	typeAAAA      uint16 = 28
)

const headerLen = 24

// rawRecord is one decoded dnsRecord value (DNS_RPC_RECORD, MS-DNSP 2.2.2.2.5).
type rawRecord struct {
	Type uint16
	Data []byte
}

// parseRecord splits one dnsRecord attribute value into type and data.
//
// Layout: DataLength u16, Type u16, Version u8, Rank u8, Flags u16,
// Serial u32, TtlSeconds u32 (big endian), Reserved u32, TimeStamp u32, Data.
func parseRecord(b []byte) (rawRecord, error) {
	if len(b) < headerLen {
		return rawRecord{}, fmt.Errorf("dnsRecord too short: %d bytes", len(b))
	}
	n := int(binary.LittleEndian.Uint16(b[0:2]))
	if headerLen+n > len(b) {
		return rawRecord{}, fmt.Errorf("dnsRecord data length %d exceeds value size %d", n, len(b)-headerLen)
	}
	return rawRecord{Type: binary.LittleEndian.Uint16(b[2:4]), Data: b[headerLen : headerLen+n]}, nil
}

// value decodes the data of a supported record into its string form. The
// second result is false for record types that are ignored.
func (r rawRecord) value() (typ, val string, ok bool, err error) {
	switch r.Type {
	case typeA:
		if len(r.Data) != 4 {
			return "", "", false, fmt.Errorf("record type A has %d bytes", len(r.Data))
		}
		return "A", netip.AddrFrom4([4]byte(r.Data)).String(), true, nil
	case typeAAAA:
		if len(r.Data) != 16 {
			return "", "", false, fmt.Errorf("record type AAAA has %d bytes", len(r.Data))
		}
		return "AAAA", netip.AddrFrom16([16]byte(r.Data)).String(), true, nil
	case typeCNAME:
		name, err := parseCountName(r.Data)
		if err != nil {
			return "", "", false, err
		}
		return "CNAME", name, true, nil
	case typeTXT:
		s, err := parseTXT(r.Data)
		if err != nil {
			return "", "", false, err
		}
		return "TXT", s, true, nil
	}
	return "", "", false, nil
}

// tombstoneTime decodes the deletion time of a tombstone record.
func (r rawRecord) tombstoneTime() (time.Time, error) {
	if r.Type != typeTombstone || len(r.Data) < 8 {
		return time.Time{}, errors.New("not a tombstone record")
	}
	return fileTime(binary.LittleEndian.Uint64(r.Data[:8])), nil
}

// fileTime converts a Windows FILETIME (100 ns ticks since 1601) to UTC.
func fileTime(ticks uint64) time.Time {
	const epochDiff = 11644473600 // seconds between 1601 and 1970
	secs := int64(ticks/10_000_000) - epochDiff
	return time.Unix(secs, int64(ticks%10_000_000)*100).UTC()
}

// parseCountName decodes DNS_COUNT_NAME: Length u8, LabelCount u8, then
// LabelCount length-prefixed labels.
func parseCountName(b []byte) (string, error) {
	if len(b) < 2 {
		return "", errors.New("name too short")
	}
	count := int(b[1])
	idx := 2
	labels := make([]string, 0, count)
	for i := 0; i < count; i++ {
		if idx >= len(b) {
			return "", errors.New("name truncated")
		}
		l := int(b[idx])
		if idx+1+l > len(b) {
			return "", errors.New("label truncated")
		}
		labels = append(labels, string(b[idx+1:idx+1+l]))
		idx += 1 + l
	}
	return strings.ToLower(strings.Join(labels, ".")), nil
}

// parseTXT joins the length-prefixed character strings of a TXT record.
func parseTXT(b []byte) (string, error) {
	var sb strings.Builder
	for idx := 0; idx < len(b); {
		l := int(b[idx])
		if idx+1+l > len(b) {
			return "", errors.New("TXT string truncated")
		}
		sb.Write(b[idx+1 : idx+1+l])
		idx += 1 + l
	}
	return sb.String(), nil
}

// parseGeneralizedTime parses LDAP times such as 20240102150405.0Z.
func parseGeneralizedTime(s string) time.Time {
	for _, layout := range []string{"20060102150405.0Z", "20060102150405Z"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}
