package config_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/basedomain"
	"github.com/sustinbebustin/understudy/internal/config"
)

// baseDomainFile is a configuration file whose one setting is the base
// domain name.
func baseDomainFile(name string) string {
	return `{"s3": {"baseDomains": [` + strconv.Quote(name) + `]}}`
}

// A listener beyond loopback takes any DNS name as a base domain, such as
// the Compose service name other containers reach understudy by. The name
// is never looked up: one under .invalid, which no DNS server answers
// (RFC 6761 6.4), is accepted too.
func TestExposedListenerTakesAnyBaseDomain(t *testing.T) {
	for _, name := range []string{"understudy", "understudy.internal", "s3.understudy", "aws-1.default.svc.cluster.local", "nowhere.invalid"} {
		f := inContainer()
		f[config.DefaultConfigFile] = baseDomainFile(name)
		cfg := load(t, nil, nil, f)
		want := []basedomain.Domain{{Name: "localhost", Loopback: true}, {Name: "s3.localhost", Loopback: true}, {Name: name}}
		if !slices.Equal(cfg.S3.BaseDomains, want) {
			t.Errorf("base domains with %q on an exposed listener = %+v, want %+v", name, cfg.S3.BaseDomains, want)
		}
	}
}

// On a loopback listener a base domain must resolve to loopback by itself;
// the refusal names the setting and what a network name needs.
func TestLoopbackListenerRefusesANetworkBaseDomain(t *testing.T) {
	for _, f := range []files{{}, inContainer()} {
		f[config.DefaultConfigFile] = `{"s3": {"baseDomains": ["s3.dev.localhost", "understudy"]}}`
		err := loadErr(t, []string{"--listen", "127.0.0.1:4566"}, nil, f)
		if err.Where != "understudy.json: s3.baseDomains[1]" {
			t.Errorf("a network base domain on loopback is refused at %q, want understudy.json: s3.baseDomains[1]", err.Where)
		}
		for _, want := range []string{`"understudy" does not resolve to loopback by itself`, "listener beyond loopback", "s3.dev.localhost"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not say %q", err, want)
			}
		}
	}
}

// A base domain is a lowercase DNS name whatever the listener: Hosts are
// compared in lowercase, and no bucket name goes in front of an address.
func TestBaseDomainsAreDNSNames(t *testing.T) {
	for _, name := range []string{
		"", ".", "under study", "-understudy", "understudy-", "a..b", "understudy.", ".understudy", "under_study",
		"Understudy", "understudy:4566", "http://understudy", "*.understudy", "172.17.0.1", "::1",
		strings.Repeat("a", 64), strings.Repeat("a.", 127) + "a",
	} {
		f := inContainer()
		f[config.DefaultConfigFile] = baseDomainFile(name)
		if err := loadErr(t, nil, nil, f); err.Where != "understudy.json: s3.baseDomains[0]" || err.Hint == "" {
			t.Errorf("base domain %q = %v, want it refused at understudy.json: s3.baseDomains[0] with a hint", name, err)
		}
	}
}

// The client commands read the same file without serve's listener rules,
// so a network base domain does not stop them.
func TestLoadHostTakesANetworkBaseDomain(t *testing.T) {
	f := files{config.DefaultConfigFile: baseDomainFile("understudy")}
	if _, err := config.LoadHost(nil, nil, f.read); err != nil {
		t.Errorf("LoadHost with a network base domain = %v, want it accepted", err)
	}
}
