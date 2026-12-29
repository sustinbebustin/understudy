// Package basedomain is the base domain type the configuration builds and
// the edge reads: a name virtual-hosted S3 addresses and execute-api hosts
// end in (ADR 0013).
package basedomain

import "strings"

// Domain is a configured base domain.
type Domain struct {
	// Name is the DNS name, in lowercase.
	Name string
	// Loopback is whether Name resolves to loopback by itself, wherever it
	// is looked up, so no outside DNS server can point it elsewhere. Only
	// such a domain is a local name, which a browser may use as a Host. The
	// configuration decides it, once, when it reads the name.
	Loopback bool
}

// Covers reports whether name, in lowercase without a port or a final dot,
// is the domain or a name under it.
func (d Domain) Covers(name string) bool {
	return name == d.Name || strings.HasSuffix(name, "."+d.Name)
}
