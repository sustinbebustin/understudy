package ec2

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/awserr"
)

// allProtocols is the IpProtocol that stands for every protocol.
const allProtocols = "-1"

// protocolOf is the protocol text names, in the form AWS answers with: a
// name for the four that have one, a number for any other (ec2.md 4.2).
func protocolOf(text *string) (string, *awserr.Error) {
	if text == nil || *text == "" {
		return "", errMissing("ipProtocol")
	}
	name := strings.ToLower(*text)
	switch name {
	case "tcp", "udp", "icmp", "icmpv6", allProtocols:
		return name, nil
	case "all":
		return allProtocols, nil
	}
	n, err := strconv.ParseUint(name, 10, 8)
	if err != nil {
		return "", errInvalidValue("Invalid value '" + *text + "' for IP protocol. Unknown protocol.")
	}
	switch n {
	case 1:
		return "icmp", nil
	case 6:
		return "tcp", nil
	case 17:
		return "udp", nil
	case 58:
		return "icmpv6", nil
	}
	return strconv.FormatUint(n, 10), nil
}

// portsOf is the port range a rule for protocol stores: required for tcp,
// udp and icmp, optional for icmpv6, ignored for any other (the IpProtocol
// documentation, ec2.md 4.2).
func portsOf(protocol string, from, to *int32) (first, last int32, refused *awserr.Error) {
	const maxPort, maxICMP = 65535, 255
	switch protocol {
	case "tcp", "udp":
		if from == nil || to == nil {
			return 0, 0, errInvalidValue("Invalid value 'Must specify both from and to ports with TCP/UDP.' for portRange.")
		}
		if *from < 0 || *to > maxPort || *from > *to {
			return 0, 0, errInvalidValue("Invalid port range: from " + strconv.Itoa(int(*from)) + " to " + strconv.Itoa(int(*to)) + "; ports are 0 to 65535, the first not above the last")
		}
		return *from, *to, nil
	case "icmp", "icmpv6":
		if from == nil && to == nil && protocol == "icmpv6" {
			return anyPort, anyPort, nil
		}
		if from == nil || to == nil {
			return 0, 0, errInvalidValue("Invalid value 'Must specify both a type and a code with ICMP.' for portRange.")
		}
		if *from < anyPort || *from > maxICMP || *to < anyPort || *to > maxICMP {
			return 0, 0, errInvalidValue("Invalid ICMP type " + strconv.Itoa(int(*from)) + " or code " + strconv.Itoa(int(*to)) + "; each is -1 to 255")
		}
		return *from, *to, nil
	}
	return anyPort, anyPort, nil
}

// hasPorts reports whether a permission for protocol shows its port range.
func hasPorts(protocol string) bool {
	return slices.Contains([]string{"tcp", "udp", "icmp", "icmpv6"}, protocol)
}

// blockOf is the peer of a CIDR block, its host bits cleared as AWS stores
// it (ec2.md 4.2).
func blockOf(kind peerKind, text *string) (peer, *awserr.Error) {
	block, err := netip.ParsePrefix(deref(text))
	if err != nil || block.Addr().Is4() != (kind == peerIPv4) || block.Addr().Is4In6() {
		return peer{}, errInvalidValue("CIDR block " + deref(text) + " is malformed")
	}
	return peer{Kind: kind, Value: block.Masked().String()}, nil
}

// maxRuleDescription is the longest description of a rule (ec2.md 4.2).
const maxRuleDescription = 255

// ruleDescription checks the description of a rule.
func ruleDescription(text *string) (string, *awserr.Error) {
	d := deref(text)
	if len(d) > maxRuleDescription || !inCharset(d) {
		return "", errInvalidValue("Invalid rule description. Valid descriptions are strings less than 256 characters from the following set:  a-zA-Z0-9. _-:/()#,@[]+=&;{}!$*")
	}
	return d, nil
}

// inCharset reports whether s holds only the characters a security group's
// name, its description and a rule's description may (ec2.md 4.1).
func inCharset(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune(" ._-:/()#,@[]+=&;{}!$*", r)
	})
}

// peerOf resolves the security group a permission names as its peer.
type peerOf func(p ec2api.UserIdGroupPair) (peer, *awserr.Error)

// expand turns permissions into one rule per peer, without ids or tags.
func expand(permissions []ec2api.IpPermission, egress bool, groupPeer peerOf) ([]rule, *awserr.Error) {
	if len(permissions) == 0 {
		return nil, errMissing("ipPermissions")
	}
	var out []rule
	for i := range permissions {
		rules, err := expandOne(&permissions[i], egress, groupPeer)
		if err != nil {
			return nil, err
		}
		out = append(out, rules...)
	}
	return out, nil
}

func expandOne(p *ec2api.IpPermission, egress bool, groupPeer peerOf) ([]rule, *awserr.Error) {
	protocol, err := protocolOf(p.IpProtocol)
	if err != nil {
		return nil, err
	}
	from, to, err := portsOf(protocol, p.FromPort, p.ToPort)
	if err != nil {
		return nil, err
	}
	var out []rule
	add := func(at peer, refused *awserr.Error, description *string) *awserr.Error {
		if refused != nil {
			return refused
		}
		text, err := ruleDescription(description)
		if err != nil {
			return err
		}
		out = append(out, rule{Traffic: traffic{Egress: egress, Protocol: protocol, FromPort: from, ToPort: to, Peer: at}, Description: text})
		return nil
	}
	for _, r := range p.IpRanges {
		at, err := blockOf(peerIPv4, r.CidrIp)
		if err := add(at, err, r.Description); err != nil {
			return nil, err
		}
	}
	for _, r := range p.Ipv6Ranges {
		at, err := blockOf(peerIPv6, r.CidrIpv6)
		if err := add(at, err, r.Description); err != nil {
			return nil, err
		}
	}
	for _, l := range p.PrefixListIds {
		if err := add(peer{Kind: peerPrefixList, Value: deref(l.PrefixListId)}, nil, l.Description); err != nil {
			return nil, err
		}
	}
	for _, g := range p.UserIdGroupPairs {
		at, err := groupPeer(g)
		if err := add(at, err, g.Description); err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, errMissing("ipRanges, ipv6Ranges, prefixListIds or groups")
	}
	return out, nil
}

// permissionsOf renders the rules of one direction as AWS lists them: one
// permission per protocol and port range, its peers by kind.
func permissionsOf(scopeAccount string, rules []rule, egress bool) []ec2api.IpPermission {
	type span struct {
		protocol string
		from, to int32
	}
	var order []span
	bySpan := map[span]*ec2api.IpPermission{}
	for _, r := range rules {
		t := r.Traffic
		if t.Egress != egress {
			continue
		}
		at := span{t.Protocol, t.FromPort, t.ToPort}
		p, ok := bySpan[at]
		if !ok {
			p = &ec2api.IpPermission{IpProtocol: new(t.Protocol)}
			if hasPorts(t.Protocol) {
				p.FromPort, p.ToPort = new(t.FromPort), new(t.ToPort)
			}
			bySpan[at] = p
			order = append(order, at)
		}
		switch t.Peer.Kind {
		case peerIPv4:
			p.IpRanges = append(p.IpRanges, ec2api.IpRange{CidrIp: new(t.Peer.Value), Description: optional(r.Description)})
		case peerIPv6:
			p.Ipv6Ranges = append(p.Ipv6Ranges, ec2api.Ipv6Range{CidrIpv6: new(t.Peer.Value), Description: optional(r.Description)})
		case peerPrefixList:
			p.PrefixListIds = append(p.PrefixListIds, ec2api.PrefixListId{PrefixListId: new(t.Peer.Value), Description: optional(r.Description)})
		case peerGroup:
			p.UserIdGroupPairs = append(p.UserIdGroupPairs, ec2api.UserIdGroupPair{GroupId: new(t.Peer.Value), UserId: new(scopeAccount), Description: optional(r.Description)})
		}
	}
	out := make([]ec2api.IpPermission, 0, len(order))
	for _, at := range order {
		out = append(out, *bySpan[at])
	}
	return out
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// optional is s, or nothing when it is empty: AWS leaves out a description
// a rule does not have.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
