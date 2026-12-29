package config

import (
	"net/netip"
	"strconv"
	"strings"

	"github.com/sustinbebustin/understudy/internal/basedomain"
)

// localStackDomain is LocalStack's public name for 127.0.0.1, the one
// loopback base domain outside localhost (ADR 0013).
const localStackDomain = "localhost.localstack.cloud"

// maxDNSName is the longest DNS name in text form (RFC 1035 2.3.4).
const maxDNSName = 253

// networkBaseDomain is the first configured base domain that does not
// resolve to loopback by itself, kept with where it was set until the
// listener is resolved.
type networkBaseDomain struct{ name, where string }

// applyBaseDomains adds the file's base domains to the default ones. where
// is the setting's name.
func (d *draft) applyBaseDomains(domains []string, where string) *Error {
	for i, domain := range domains {
		at := where + "[" + strconv.Itoa(i) + "]"
		if reason := baseDomainReason(domain); reason != "" {
			return &Error{Where: at, Reason: quote(domain) + " " + reason, Hint: "write the DNS name clients put a bucket in front of, without a scheme or port, such as s3.dev.localhost"}
		}
		base := newBaseDomain(domain)
		if d.networkBase == nil && !base.Loopback {
			d.networkBase = &networkBaseDomain{name: domain, where: at}
		}
		d.cfg.S3.BaseDomains = append(d.cfg.S3.BaseDomains, base)
	}
	return nil
}

// resolveBaseDomains refuses a base domain that does not resolve to
// loopback by itself unless the main listener is exposed (ADR 0013,
// amendment 2026-12-29): a loopback listener is reached by no other name.
// No name is looked up.
func (d *draft) resolveBaseDomains() *Error {
	if d.networkBase == nil {
		return nil
	}
	if _, exposed := d.cfg.Listen.(Exposed); exposed {
		return nil
	}
	return &Error{
		Where: d.networkBase.where,
		Reason: quote(d.networkBase.name) + " does not resolve to loopback by itself, and such a name needs a listener beyond loopback, while the main listener is " +
			d.cfg.Listen.AddrPort().String(),
		Hint: "use a name under localhost, such as s3.dev.localhost, or " + localStackDomain +
			" for LocalStack migrations, or listen beyond loopback, such as --listen 0.0.0.0:" + strconv.Itoa(int(d.cfg.Listen.AddrPort().Port())),
	}
}

// newBaseDomain is the base domain name. It resolves to loopback by itself
// when it is localhost, a name under it (RFC 6761 6.3), or
// localhost.localstack.cloud (ADR 0013).
func newBaseDomain(name string) basedomain.Domain {
	return basedomain.Domain{
		Name:     name,
		Loopback: name == "localhost" || strings.HasSuffix(name, ".localhost") || name == localStackDomain,
	}
}

// baseDomainReason says why domain cannot be a base domain on any listener;
// empty when it can. The edge compares Hosts in lowercase, and a bucket name
// goes only in front of a name.
func baseDomainReason(domain string) string {
	if _, err := netip.ParseAddr(domain); err == nil {
		return "is an IP address, which clients address S3 path style at"
	}
	if len(domain) > maxDNSName {
		return "is longer than the " + strconv.Itoa(maxDNSName) + " characters of a DNS name"
	}
	if reason := domainReason(domain); reason != "" {
		return reason
	}
	if domain != strings.ToLower(domain) {
		return "has uppercase letters; write it in lowercase"
	}
	return ""
}
