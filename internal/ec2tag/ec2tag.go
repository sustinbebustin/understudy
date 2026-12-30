// Package ec2tag is what EC2 accepts as a tag (ec2.md 4.4): one set of
// rules for the tags the configuration declares under ec2.vpcs and those a
// call sends.
package ec2tag

import (
	"strings"
	"unicode/utf8"
)

// The limits of a resource's tags, lengths in characters.
const (
	MaxPerResource = 50
	MaxKey         = 127
	MaxValue       = 256
)

// ReservedPrefix starts the keys only AWS may set, in any casing.
const ReservedPrefix = "aws:"

// Fault is what is wrong with a tag.
type Fault string

// The faults of a tag, in the order Check looks for them.
const (
	None         Fault = ""
	EmptyKey     Fault = "empty key"
	ReservedKey  Fault = "reserved key"
	KeyTooLong   Fault = "key too long"
	ValueTooLong Fault = "value too long"
)

// Check returns the first fault of a tag, None for one EC2 accepts.
func Check(key, value string) Fault {
	switch {
	case key == "":
		return EmptyKey
	case strings.HasPrefix(strings.ToLower(key), ReservedPrefix):
		return ReservedKey
	case utf8.RuneCountInString(key) > MaxKey:
		return KeyTooLong
	case utf8.RuneCountInString(value) > MaxValue:
		return ValueTooLong
	}
	return None
}
