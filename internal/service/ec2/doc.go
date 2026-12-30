// Package ec2 implements the part of Amazon EC2 a serverless configuration
// touches: lookups of VPCs, subnets and Availability Zones, and security
// groups with their rules and tags. All of it is stored only: no packet is
// filtered and no network exists. Creating, changing or deleting a VPC or a
// subnet answers 501, as does the rest of EC2.
//
// A VPC exists without being created: every account and Region has a
// default one with ids derived from the two, and the configuration declares
// the others (ec2.vpcs).
package ec2
