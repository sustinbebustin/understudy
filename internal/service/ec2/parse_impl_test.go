package ec2

import (
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// filterText draws text over a small alphabet, so that patterns and values
// meet: the wildcards, the escape, and characters of one and two bytes.
func filterText(t *rapid.T, label string) string {
	return rapid.StringOfN(rapid.SampledFrom([]rune(`ab*?\é`)), 0, 8, -1).Draw(t, label)
}

// likeRegexp writes a filter pattern as the regular expression it stands
// for: * is any run of characters, ? one, and a backslash takes the next
// character as it is (ec2.md 6).
func likeRegexp(pattern string) *regexp.Regexp {
	var b strings.Builder
	literal := false
	for _, r := range pattern {
		switch {
		case literal:
			b.WriteString(regexp.QuoteMeta(string(r)))
			literal = false
		case r == '\\':
			literal = true
		case r == '*':
			b.WriteString(".*")
		case r == '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	if literal { // nothing follows the backslash, so it is one
		b.WriteString(`\\`)
	}
	return regexp.MustCompile(`(?s)\A` + b.String() + `\z`)
}

func TestLikeMatchesAsItsRegexp(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		pattern, value := filterText(t, "pattern"), filterText(t, "value")
		if got, want := like(pattern, value), likeRegexp(pattern).MatchString(value); got != want {
			t.Fatalf("like(%q, %q) = %v, want %v", pattern, value, got, want)
		}
	})
}

// An escaped value is a pattern for itself alone.
func TestLikeEscapes(t *testing.T) {
	escape := strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`)
	rapid.Check(t, func(t *rapid.T) {
		value, other := filterText(t, "value"), filterText(t, "other")
		if !like(escape.Replace(value), value) {
			t.Fatalf("%q escaped does not match itself", value)
		}
		if other != value && like(escape.Replace(value), other) {
			t.Fatalf("%q escaped matches %q", value, other)
		}
	})
}

// The IANA numbers of the protocols AWS answers with a name for (ec2.md
// 4.2).
func protocolNames() map[uint8]string {
	return map[uint8]string{1: "icmp", 6: "tcp", 17: "udp", 58: "icmpv6"}
}

// Every number from 0 to 255 is a protocol, however it is padded, and reads
// back as its name or as the bare number.
func TestProtocolNumbers(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.Uint8().Draw(t, "number")
		text := strings.Repeat("0", rapid.IntRange(0, 2).Draw(t, "zeros")) + strconv.Itoa(int(n))
		want, named := protocolNames()[n]
		if !named {
			want = strconv.Itoa(int(n))
		}
		if got, err := protocolOf(&text); err != nil || got != want {
			t.Fatalf("protocolOf(%q) = %q, %v, want %q", text, got, err, want)
		}
	})
}

// What protocolOf accepts is in the form it answers with, so a rule read
// back can be sent again; anything else is refused.
func TestProtocolIsStable(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		text := rapid.OneOf(
			rapid.StringMatching(`-?[0-9]{1,4}`), rapid.String(),
			rapid.SampledFrom([]string{"TCP", "Udp", "icmp", "ICMPv6", "all", "ALL", "-1"}),
		).Draw(t, "text")
		got, err := protocolOf(&text)
		if err != nil {
			return
		}
		again, err := protocolOf(&got)
		if err != nil || again != got {
			t.Fatalf("protocolOf(%q) = %q, which reads back as %q, %v", text, got, again, err)
		}
		n, bad := strconv.ParseUint(got, 10, 8)
		_, hasName := protocolNames()[uint8(n)]
		if named := slices.Contains([]string{"tcp", "udp", "icmp", "icmpv6", "-1"}, got); named == (bad == nil) || (bad == nil && hasName) {
			t.Fatalf("protocolOf(%q) = %q, want a name, -1 or the number of a protocol without a name", text, got)
		}
	})
}

// tcp and udp take a range of ports in order, icmp and icmpv6 a type and a
// code, and any other protocol covers every port whatever is sent (ec2.md
// 4.2).
func TestPortRanges(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		protocol := rapid.SampledFrom([]string{"tcp", "udp", "icmp", "icmpv6", "-1", "50"}).Draw(t, "protocol")
		port := rapid.Ptr(rapid.OneOf(rapid.Int32Range(-2, 300), rapid.Int32Range(65534, 65537), rapid.Int32()), true)
		from, to := port.Draw(t, "from"), port.Draw(t, "to")
		var valid bool
		wantFrom, wantTo := int32(anyPort), int32(anyPort)
		switch protocol {
		case "tcp", "udp":
			valid = from != nil && to != nil && 0 <= *from && *from <= *to && *to <= 65535
		case "icmp", "icmpv6":
			valid = from != nil && to != nil && -1 <= min(*from, *to) && max(*from, *to) <= 255
		}
		if valid {
			wantFrom, wantTo = *from, *to
		}
		if protocol == "-1" || protocol == "50" || (protocol == "icmpv6" && from == nil && to == nil) {
			valid = true
		}
		first, last, err := portsOf(protocol, from, to)
		if (err == nil) != valid || (valid && (first != wantFrom || last != wantTo)) {
			t.Fatalf("portsOf(%s) = %d, %d, %v, want %d, %d, accepted %v", protocol, first, last, err, wantFrom, wantTo, valid)
		}
	})
}

// A block is stored without host bits, so every address of it names the
// same peer, and what is stored reads back as itself (ec2.md 4.2).
func TestBlocks(t *testing.T) {
	kinds := map[peerKind]*rapid.Generator[netip.Addr]{
		peerIPv4: rapid.Custom(func(t *rapid.T) netip.Addr {
			return netip.AddrFrom4([4]byte(rapid.SliceOfN(rapid.Byte(), 4, 4).Draw(t, "IPv4")))
		}),
		peerIPv6: rapid.Custom(func(t *rapid.T) netip.Addr {
			return netip.AddrFrom16([16]byte(rapid.SliceOfN(rapid.Byte(), 16, 16).Draw(t, "IPv6")))
		}).Filter(func(a netip.Addr) bool { return !a.Is4In6() }),
	}
	other := map[peerKind]peerKind{peerIPv4: peerIPv6, peerIPv6: peerIPv4}
	rapid.Check(t, func(t *rapid.T) {
		kind := rapid.SampledFrom([]peerKind{peerIPv4, peerIPv6}).Draw(t, "kind")
		addr := kinds[kind].Draw(t, "address")
		sent := netip.PrefixFrom(addr, rapid.IntRange(0, addr.BitLen()).Draw(t, "bits"))
		text := sent.String()
		got, err := blockOf(kind, &text)
		if err != nil {
			t.Fatalf("blockOf(%s, %s) = %v", kind, text, err)
		}
		stored, bad := netip.ParsePrefix(got.Value)
		if bad != nil || got.Kind != kind || stored.Bits() != sent.Bits() || !stored.Contains(addr) || stored.Addr() != stored.Masked().Addr() {
			t.Fatalf("blockOf(%s, %s) = %+v, want the block of the address without host bits", kind, text, got)
		}
		if again, err := blockOf(kind, &got.Value); err != nil || again != got {
			t.Fatalf("%+v reads back as %+v, %v", got, again, err)
		}
		if _, err := blockOf(other[kind], &text); err == nil {
			t.Fatalf("%s is taken for %s", text, other[kind])
		}
	})
}
