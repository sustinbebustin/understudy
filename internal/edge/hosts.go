package edge

import (
	"context"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/basedomain"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

const (
	// maxSeenHosts bounds the names SeenHosts holds, since clients choose
	// them. Past it a new name is not remembered, so a lookalike of that
	// name or under it goes unadvised rather than advised every time.
	maxSeenHosts = 1024
	// maxHostName is the longest DNS name in text form (RFC 1035 2.3.4). A
	// longer Host is no name a client resolved, and is not remembered.
	maxHostName = 253
)

// SeenHosts is the set of names a listener has been addressed by, which
// tells an S3 request that looks virtual-hosted under one of them
// (lookalike) from one to a dotted path-style endpoint. It holds only names
// that are neither local nor under a base domain, lives in memory alone and
// is no part of a snapshot. The zero value is an empty set ready to use.
type SeenHosts struct {
	mu sync.RWMutex
	// names holds each name with whether it was advised about as a
	// lookalike.
	names map[string]bool
}

// Forget empties the set, as a reset and a snapshot load do.
func (s *SeenHosts) Forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.names = nil
}

func (s *SeenHosts) has(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.names[name]
	return ok
}

func (s *SeenHosts) add(name string) {
	if len(name) > maxHostName || s.has(name) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.names == nil {
		s.names = map[string]bool{}
	}
	// Another request may have added name, and been advised, since has.
	if _, held := s.names[name]; !held && len(s.names) < maxSeenHosts {
		s.names[name] = false
	}
}

// advise reports whether name is remembered and was not advised about
// before, and records that it now is.
func (s *SeenHosts) advise(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	advised, ok := s.names[name]
	if !ok || advised {
		return false
	}
	s.names[name] = true
	return true
}

// unconfiguredHost returns the name in a Host header that is none of the
// names understudy knows: not empty, an IP literal, localhost or a name
// under it, or a base domain or a name under one.
func (h *Handler) unconfiguredHost(host string) (string, bool) {
	name := hostName(host)
	underBase := func(base basedomain.Domain) bool { return base.Covers(name) }
	if name == "" || isLocalhost(name) || slices.ContainsFunc(h.opts.S3BaseDomains, underBase) {
		return "", false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return "", false
	}
	return name, true
}

// lookalike is a path-style S3 request that looks virtual-hosted under a
// name that is not a base domain (ADR 0013, amendment 2026-12-29): its Host
// puts one label, which could name a bucket, in front of a name the
// listener has been addressed by. It is routed as sent; whether it is one
// is a guess, so understudy only says so.
type lookalike struct{ host, label, parent string }

// lookalikeOf returns the lookalike a request claimed by rt is, or nil.
func (h *Handler) lookalikeOf(rt route, host string) *lookalike {
	// S3 serves a request on a host outside the base domains path style.
	name, ok := h.unconfiguredHost(host)
	if !ok || routedService(rt) != "s3" {
		return nil
	}
	label, parent, dotted := strings.Cut(name, ".")
	if !dotted || !dnsBucket.MatchString(label) || !h.seen.has(parent) {
		return nil
	}
	return &lookalike{host: name, label: label, parent: parent}
}

// fix is what makes the request reach the bucket the client meant.
func (l *lookalike) fix() string {
	return "add " + strconv.Quote(l.parent) + " to s3.baseDomains in the configuration file, or use path-style addressing in the client" +
		" (UsePathStyle in the Go SDK, forcePathStyle in the JavaScript SDK, s3_use_path_style in Terraform)"
}

// text says what the request looks like and how to fix it.
func (l *lookalike) text() string {
	return "This request looks virtual-hosted under a name that is not a base domain: its Host " + strconv.Quote(l.host) +
		" puts " + strconv.Quote(l.label) + " in front of " + strconv.Quote(l.parent) + ", a name this listener has been addressed by." +
		" understudy read it as path-style S3. If " + strconv.Quote(l.label) + " is the bucket, " + l.fix()
}

// explain is e, the answer to a lookalike that names no path-style
// operation, with a message that names its addressing style.
func (l *lookalike) explain(e *awserr.Error) *awserr.Error {
	out := *e
	out.Message = l.text() + ". Nothing was changed."
	return &out
}

// adviseLookalike warns and journals an advisory caused by c, once per
// Host, when the request c serves is a lookalike.
func (h *Handler) adviseLookalike(ctx context.Context, x *exchange, c *kernel.Call) {
	l := x.lookalike
	if l == nil || !h.seen.advise(l.host) {
		return
	}
	h.log.LogAttrs(ctx, slog.LevelWarn, "an S3 request looks virtual-hosted under a name that is not a base domain; it was read as path style",
		slog.String("host", l.host), slog.String("parent", l.parent), slog.String("fix", l.fix()),
		slog.String("operation", c.OperationID().String()), slog.String("request_id", string(x.id)))
	c.Record(ctx, c.Scope(), journal.Advisory{Kind: journal.AdvisoryHostNotBaseDomain, Text: l.text()})
}
