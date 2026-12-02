package ad

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
)

// Scope of a directory search.
type Scope int

// Search scopes.
const (
	ScopeBase Scope = iota
	ScopeOneLevel
)

// Entry is one directory entry. Attribute names are lower case.
type Entry struct {
	DN     string
	Values map[string][][]byte
}

// First returns the first value of an attribute as a string.
func (e Entry) First(attr string) string {
	if v := e.Values[strings.ToLower(attr)]; len(v) > 0 {
		return string(v[0])
	}
	return ""
}

// Strings returns all values of an attribute as strings.
func (e Entry) Strings(attr string) []string {
	var out []string
	for _, v := range e.Values[strings.ToLower(attr)] {
		out = append(out, string(v))
	}
	return out
}

// Conn is a bound directory connection.
type Conn interface {
	// Search returns all entries, using paged results.
	Search(base string, scope Scope, filter string, attrs []string) ([]Entry, error)
	Close()
}

// Dialer connects and binds to one directory server.
type Dialer func(ctx context.Context, url string) (Conn, error)

// DialOptions describe the LDAPS connection.
type DialOptions struct {
	BindDN     string
	Password   func() (string, error)
	CAFile     string
	ServerName string
	Timeout    time.Duration
	PageSize   int
}

// NewDialer returns a Dialer for real LDAPS servers. TLS verification is
// always on; CAFile only adds trusted roots.
func NewDialer(o DialOptions) Dialer {
	return func(ctx context.Context, url string) (Conn, error) {
		tlsCfg, err := tlsConfig(o)
		if err != nil {
			return nil, err
		}
		pw, err := o.Password()
		if err != nil {
			return nil, fmt.Errorf("read bind password: %w", err)
		}
		conn, err := ldap.DialURL(url,
			ldap.DialWithDialer(&net.Dialer{Timeout: o.Timeout}),
			ldap.DialWithTLSConfig(tlsCfg))
		if err != nil {
			return nil, fmt.Errorf("connect %s: %w", url, err)
		}
		conn.SetTimeout(o.Timeout)
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		c := &ldapConn{conn: conn, stop: stop, pageSize: o.PageSize, timeout: o.Timeout}
		if err := conn.Bind(o.BindDN, pw); err != nil {
			c.Close()
			return nil, fmt.Errorf("bind to %s: %w", url, err)
		}
		return c, nil
	}
}

func tlsConfig(o DialOptions) (*tls.Config, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if o.CAFile != "" {
		pem, err := os.ReadFile(o.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read ca_file: %w", err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("ca_file contains no certificates")
		}
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: o.ServerName}, nil
}

type ldapConn struct {
	conn     *ldap.Conn
	stop     func() bool
	pageSize int
	timeout  time.Duration
}

// Close implements Conn.
func (c *ldapConn) Close() {
	c.stop()
	_ = c.conn.Close()
}

// Search implements Conn.
func (c *ldapConn) Search(base string, scope Scope, filter string, attrs []string) ([]Entry, error) {
	ls := ldap.ScopeBaseObject
	if scope == ScopeOneLevel {
		ls = ldap.ScopeSingleLevel
	}
	req := ldap.NewSearchRequest(base, ls, ldap.NeverDerefAliases, 0, int(c.timeout.Seconds()), false, filter, attrs, nil)
	res, err := c.conn.SearchWithPaging(req, uint32(c.pageSize))
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(res.Entries))
	for _, e := range res.Entries {
		ent := Entry{DN: e.DN, Values: make(map[string][][]byte, len(e.Attributes))}
		for _, a := range e.Attributes {
			ent.Values[strings.ToLower(a.Name)] = a.ByteValues
		}
		out = append(out, ent)
	}
	return out, nil
}
