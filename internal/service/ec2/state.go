package ec2

import (
	"maps"
	"slices"
	"strings"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/protocol/jsonx"
	"github.com/sustinbebustin/understudy/internal/store"
)

// State is the EC2 state of one account and Region: the security groups
// created in it, and each default group once a call changed it. VPCs and
// subnets are no state: they come from the configuration and from the
// scope itself, so a reset leaves them in place.
type State struct {
	// Groups are by id. A group is a value, replaced on change and never
	// mutated in place, so one read out of a cell never aliases it.
	Groups map[string]group `json:"groups"`
}

func newState(aws.Scope) State { return State{Groups: map[string]group{}} }

// IsZero reports whether the scope's groups are the predefined ones alone;
// snapshots skip such a scope.
func (s *State) IsZero() bool { return len(s.Groups) == 0 }

// Partitioned finds IsZero by a type assertion; this keeps a rename from
// silently dropping the skip.
var _ store.Zeroer = (*State)(nil)

func codec() store.Codec {
	c := jsonx.NewCodec()
	return store.Codec{Marshal: c.Marshal, Unmarshal: c.Unmarshal}
}

// group is one security group.
type group struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	VPC         string            `json:"vpc"`
	Tags        map[string]string `json:"tags,omitempty"`
	// Rules are in the order they were added.
	Rules []rule `json:"rules,omitempty"`
}

// rule is one security group rule. Nothing enforces it.
type rule struct {
	ID          string            `json:"id"`
	Traffic     traffic           `json:"traffic"`
	Description string            `json:"description,omitempty"`
	Tags        map[string]string `json:"tags,omitempty"`
}

// traffic is what a rule allows. A group holds no two rules with one
// traffic, whatever their descriptions (ec2.md 4.2), so it is comparable.
type traffic struct {
	Direction direction `json:"direction"`
	// Protocol is tcp, udp, icmp, icmpv6, the number of another protocol,
	// or -1 for all.
	Protocol string `json:"protocol"`
	// FromPort and ToPort are the port range, or the ICMP type and code;
	// anyPort where the protocol has none.
	FromPort int32 `json:"fromPort"`
	ToPort   int32 `json:"toPort"`
	Peer     peer  `json:"peer"`
}

// direction is which way the traffic of a rule goes, seen from the group's
// members.
type direction string

const (
	ingress direction = "ingress"
	egress  direction = "egress"
)

// anyPort is the port of a rule for a protocol without ports, and the ICMP
// type or code that stands for all.
const anyPort = -1

// peer is the other end of a rule's traffic: one value of one kind.
type peer struct {
	Kind peerKind `json:"kind"`
	// Value is a CIDR block without host bits, a prefix list id or a
	// security group id, by Kind.
	Value string `json:"value"`
}

type peerKind string

const (
	peerIPv4       peerKind = "ipv4"
	peerIPv6       peerKind = "ipv6"
	peerPrefixList peerKind = "prefix-list"
	peerGroup      peerKind = "group"
)

// defaultGroupName is the name of the security group every VPC comes with,
// which no created group may take (ec2.md 4.1).
const defaultGroupName = "default"

func (g group) isDefault() bool { return g.Name == defaultGroupName }

// allTraffic is the rule traffic a new group's one egress rule and a
// default group's two rules allow.
func allTraffic(d direction, p peer) traffic {
	return traffic{Direction: d, Protocol: allProtocols, FromPort: anyPort, ToPort: anyPort, Peer: p}
}

func anyIPv4() peer { return peer{Kind: peerIPv4, Value: "0.0.0.0/0"} }

// defaultGroup is the security group v comes with, as AWS creates it:
// everything in from its members, everything out (ec2.md 3.2). Its id and
// its rules' ids are derived.
func (v VPC) defaultGroup() group {
	id := predefinedID(v.Scope, "sg", v.ID)
	return group{
		ID: id, Name: defaultGroupName, Description: "default VPC security group", VPC: v.ID,
		Rules: []rule{
			{ID: predefinedID(v.Scope, "sgr", v.ID+"/ingress"), Traffic: allTraffic(ingress, peer{Kind: peerGroup, Value: id})},
			{ID: predefinedID(v.Scope, "sgr", v.ID+"/egress"), Traffic: allTraffic(egress, anyIPv4())},
		},
	}
}

// view is the security groups of one scope: those st holds over the
// default groups of vpcs. It reads st, so it lives only as long as the
// cell's lock is held.
type view struct {
	st   *State
	vpcs []VPC
}

// group returns the group id.
func (v view) group(id string) (group, bool) {
	if g, ok := v.st.Groups[id]; ok {
		return g, true
	}
	for i := range v.vpcs {
		if g := v.vpcs[i].defaultGroup(); g.ID == id {
			return g, true
		}
	}
	return group{}, false
}

// groups returns every group, in no order.
func (v view) groups() []group {
	out := slices.Collect(maps.Values(v.st.Groups))
	for i := range v.vpcs {
		if g := v.vpcs[i].defaultGroup(); !v.holds(g.ID) {
			out = append(out, g)
		}
	}
	return out
}

func (v view) holds(id string) bool {
	_, ok := v.st.Groups[id]
	return ok
}

// named returns the group of the VPC vpc with the name name, which AWS
// compares without regard to case (ec2.md 4.1).
func (v view) named(vpc, name string) (group, bool) {
	groups := v.groups()
	i := slices.IndexFunc(groups, func(g group) bool { return g.VPC == vpc && strings.EqualFold(g.Name, name) })
	if i < 0 {
		return group{}, false
	}
	return groups[i], true
}

// defaultVPC is the scope's default VPC.
func (v view) defaultVPC() VPC {
	i := slices.IndexFunc(v.vpcs, func(vpc VPC) bool { return vpc.isDefault })
	return v.vpcs[i]
}
