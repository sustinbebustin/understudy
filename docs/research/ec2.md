# EC2: VPC lookups and security groups

Scope: the part of Amazon EC2 that Terraform calls on the way to a Lambda function with a `vpc_config`: the `aws_vpc`, `aws_subnet`, `aws_subnets` and `aws_security_group` data sources, the `aws_security_group` resource with inline rules, the `aws_vpc_security_group_ingress_rule` and `aws_vpc_security_group_egress_rule` resources, and tags on groups and rules. The wire protocol, `ec2Query`, is in [ADR 0021](../adr/0021-ec2query-protocol.md). Networking is out of scope.

## 1. Sources and evidence labels

Nothing here was recorded against AWS, and no AWS documentation page was fetched for this note. It was written on 2026-12-30 from the sources below, all on disk but the provider's source, which was fetched from GitHub.

| Label | Meaning |
|---|---|
| model | the pinned Smithy model `third_party/api-models-aws/models/ec2/service/2016-11-15/ec2-2016-11-15.json`, its documentation text included |
| cli | the worked examples AWS ships with the AWS CLI 2.43.7 (`awscli/examples/ec2/*.rst`). AWS-authored output, edited for publication: ids are placeholders and one example shows fields that contradict each other |
| tf-observed | requests AWS provider 6.68.0 sent under Terraform 1.17.3 to understudy built on 2026-12-30, from the provider's debug log, applying, updating and destroying `conformance/terraform/ec2.tf` |
| tf-source | the source of [terraform-provider-aws](https://github.com/hashicorp/terraform-provider-aws), read on 2026-12-30 at tag `v6.68.0`, the version `conformance/terraform` pins, and at `v6.75.0`, the version issue #49 reports. Paths are that repository's; a bare file name is in `internal/service/ec2/`. What is cited is the same at both tags unless the text says otherwise. The source says what the provider sends and tolerates; that AWS behaves to match is an inference from the provider working |
| moto | moto 5.2.3's source. Another emulator: evidence of a spelling, not of AWS's behavior |
| inferred | derived here; the reasoning is given |
| UNVERIFIED | no source fixes the behavior; section 8 lists what understudy does and the case, `EC2-NN`, that would record AWS's answer |

## 2. What Terraform calls

The operations are read from the provider (tf-source, files in the last column). `conformance/terraform/ec2.tf` causes each call but those marked "not run", though not with every filter (tf-observed). The `aws_availability_zones` row is tf-observed only.

| Configuration | Operations | Source |
|---|---|---|
| `data "aws_vpc"` | `DescribeVpcs` by `VpcId.1` and the filters `cidr`, `dhcp-options-id`, `isDefault` and `state`; `DescribeVpcAttribute` for `enableDnsHostnames`, `enableDnsSupport` and `enableNetworkAddressUsageMetrics`; `DescribeRouteTables` with `association.main` `true` and `vpc-id` | `vpc_data_source.go`, `find.go` |
| `data "aws_subnet"` | `DescribeSubnets` by `SubnetId.1` and the filters `availabilityZone`, `availabilityZoneId`, `defaultForAz`, `state`, `vpc-id`, `cidrBlock` and `ipv6-cidr-block-association.ipv6-cidr-block` | `vpc_subnet_data_source.go` |
| `data "aws_subnets"` | `DescribeSubnets` by filter | `vpc_subnets_data_source.go` |
| `data "aws_security_group"` | `DescribeSecurityGroups` by `GroupId.1` and the filters `group-name` and `vpc-id` | `vpc_security_group_data_source.go` |
| `data "aws_availability_zones"` | `DescribeAvailabilityZones` with `state` | |
| `aws_security_group` create | `CreateSecurityGroup` with tags; `DescribeSecurityGroups` until it finds the group three times in a row; `RevokeSecurityGroupEgress` of the IPv4 default rule, then of the IPv6 one; then the rules of an update | `vpc_security_group.go`, `wait.go` |
| read | `DescribeSecurityGroups` by `GroupId.1`, whose answer also gives the tags | `vpc_security_group.go`, `find.go` |
| update | the tag calls below; `DescribeSecurityGroups`; then for ingress, and after it egress, `RevokeSecurityGroupIngress` or `Egress` of the rules that went, by permission, and the matching authorize of the new ones | `vpc_security_group.go` |
| delete | `DescribeNetworkInterfaces` with `group-id`; `DeleteSecurityGroup`; `DescribeSecurityGroups` until the group is not found. With `revoke_rules_on_delete` (not run), before `DeleteSecurityGroup` also `DescribeSecurityGroups`, `DescribeSecurityGroupRules` with `group-id` and a revoke by `SecurityGroupRuleId.1` per rule | `vpc_security_group.go`, `vpc_network_interface.go` |
| `aws_vpc_security_group_*_rule` create | `AuthorizeSecurityGroupIngress` or `Egress` with one permission and a `security-group-rule` tag specification | `vpc_security_group_ingress_rule.go`, `vpc_security_group_egress_rule.go` |
| read | `DescribeSecurityGroupRules` by `SecurityGroupRuleId.1`, whose answer also gives the tags | the same, `find.go` |
| update | the first two tag calls below; `ModifySecurityGroupRules` when anything but tags changed | the same |
| delete | `RevokeSecurityGroupIngress` or `Egress` by `SecurityGroupRuleId.1` | the same |
| tags of either resource, on update | `DeleteTags` with key and value for each tag that went or changed key, then `CreateTags` for the new and changed ones; for `aws_security_group` also `DescribeTags` with `resource-id` (finding 6) | `tags_gen.go`, `internal/provider/sdkv2/tags_interceptor.go`, `internal/provider/framework/tags_interceptor.go` |

Every data source also turns its `tags` into `tag:<key>` filters and passes the filters of its `filter` blocks on by name.

What follows from it:

1. **`data "aws_vpc"` with `default = true` filters on `isDefault`**, not the documented `is-default` (model). Against AWS the data source works, so AWS takes both names (inferred); moto has both too. The camel-case spellings of the subnet filters are documented (section 6).
2. **A new group must have the default IPv4 egress rule.** The provider revokes `-1` to `0.0.0.0/0`, sent with ports 0 to 0, and fails on any error. It then revokes `-1` to `::/0` and tolerates `InvalidPermission.NotFound`, and an `InvalidParameterValue` whose text has `remote-ipv6-range` (tf-source, `vpc_security_group.go`). So a revoke by permission of protocol `-1` matches the default rule with those ports, though the rule reports -1 to -1 (4.2).
3. **`DescribeRouteTables` may fail.** The provider logs a warning and leaves `main_route_table_id` empty (tf-source, `vpc_data_source.go`), while a failed `DescribeVpcAttribute` is an error; tf-observed with understudy's 501, on every read of `data "aws_vpc"`. Route tables are out of scope, so understudy does not bind it.
4. **Deleting a group ends on `InvalidGroup.NotFound`** or `InvalidSecurityGroupID.NotFound`, and retries `DependencyViolation` and `InvalidGroup.InUse` (tf-source, `vpc_security_group.go`, `find.go`). Before it, the provider lists the network interfaces that use the group and detaches the ones AWS services left behind; with none listed it calls nothing more. v6.75.0 sends `MaxResults` 1000 with that listing, v6.68.0 none.
5. **`referenced_security_group_id` drifts when the provider does not know its account.** `ReferencedGroupInfo` carries the `UserId` of the group's owner, the caller's own account included (cli: `describe-security-group-rules`, `authorize-security-group-ingress`). The provider writes `<account>/<group>` unless that is its own account (tf-source, `flattenReferencedSecurityGroup` in `vpc_security_group_ingress_rule.go`), which it does not know under `skip_credentials_validation` and `skip_requesting_account_id`. Every plan then shows a change. That is the provider's doing and would be so against AWS; a provider block without the two settings plans empty.
6. **`aws_security_group` calls `DescribeTags` after an update whose planned `tags_all` is not wholly known.** A tag with an empty value is enough to cause that, by the provider's own comment (tf-source, `internal/provider/sdkv2/tags_interceptor.go`). An error fails the apply; tf-observed with understudy's 501, before it bound the operation. The rule resources are on the provider's other framework, whose interceptor has no such step on update.

understudy binds the seventeen operations of the table other than `DescribeRouteTables`; `codegen/services/ec2.json` lists them. One of the seventeen, `DescribeAvailabilityZones`, is outside the list the brief of issue #49 asks for: only `data "aws_availability_zones"` calls it, and nothing in scope does. It is bound because the issue itself suggested it, configurations that look up subnets often pick them by the zones it lists, and it needs no state: it answers the zones the default subnets are in (3.2).

## 3. Objects that exist without being created

### 3.1 Id formats

An id is a prefix, `-`, and lower-case hexadecimal digits: `vpc-1a2b3c4d` and `sg-903004f8` with 8, `sg-1234567890abcdef0`, `sgr-0b15794cdb17bf29c` and `subnet-0987a87c8b37348ef` with 17 (cli). The 17-digit ids AWS shows as generated (`sgr-01afa97ef3e1bedfc`, `sgr-0397bbcc01e974db3`, `subnet-02a95061c45f372ee`) start with 0 (cli); that every one does is inferred. moto accepts 8 to 17 digits. understudy mints and derives 17 digits starting with 0, and takes 8 or 17 under `ec2.vpcs`.

### 3.2 Default objects and zones

- A default VPC has a `/16` IPv4 block and a default subnet in each Availability Zone; a Region has at most one (model, `CreateDefaultVpc`). A default subnet has a `/20` (model, `CreateDefaultSubnet`). The block is `172.31.0.0/16` (inferred: well known; cli shows a default subnet at `172.31.80.0/20`).
- Every VPC has a default security group (model, `CreateSecurityGroup`: "You have a default security group for use in your VPC"), named `default` (cli, `describe-security-groups` example 2). It has a rule that lets its members reach each other (model). cli shows a group with exactly that inbound rule, protocol `-1` from the group itself, and one outbound rule, `-1` to `0.0.0.0/0`. Its description, `default VPC security group`, is inferred from moto.
- **Zones**: understudy gives every Region the zones `a`, `b` and `c`, each with a default subnet, `172.31.0.0/20`, `172.31.16.0/20` and `172.31.32.0/20` in that order. This is a choice, labelled `inferred` (switch `ec2.region.zones`). AWS's Regions have other sets, and AWS documents no block per zone.
- A zone id is the Region's short form and a number: `usw2-az1` for `us-west-2a` in cli, `use1-az1` in the model. AWS maps letters to ids per account, so the letter's place in the alphabet is understudy's mapping (inferred). The group is `us-east-1-zg-1` (model); cli's older example has the bare Region name.
- A zone is named after its Region: with a letter, `us-east-1a`; for a Local Zone with a location, a number and a letter, `us-west-2-lax-1a`; for a Wavelength Zone `us-east-1-wl1-bos-wlz-1`, which ends in `-wlz-` and a number (model, the `zone-name` filter of `DescribeAvailabilityZones`). That every zone follows one of the three forms is inferred from these examples; `ec2.vpcs` takes a subnet's zone in any of them.
- Ids of default objects are derived from the account, the Region and the object's name, so they are the same in every run (ADR 0018, amendment of 2026-12-30). AWS's are random.

### 3.3 What a VPC and a subnet report

- `DescribeVpcs` members are those of the cli example: `State` `available`, `InstanceTenancy` `default`, one `CidrBlockAssociationSet` entry in state `associated` with a `vpc-cidr-assoc-` id. understudy leaves out `DhcpOptionsId`: it models no DHCP option set, and an id that nothing can describe would be an invented value.
- `DescribeSubnets` likewise, with `HostnameType` `ip-name` and every other launch option false (cli). `MapPublicIpOnLaunch` is true in one default subnet of the example and false in the other; understudy answers true for a default subnet (inferred: AWS creates them public).
- AWS reserves the first four and the last address of a subnet (model, `CreateSubnet`), so `AvailableIpAddressCount` of an empty `/20` is 4091. A subnet's block is a `/16` to a `/28` and overlaps no other in the VPC (model).
- `enableDnsSupport` is true for every VPC; `enableDnsHostnames` is true for a default VPC and false for one created by the API; `enableNetworkAddressUsageMetrics` is false (inferred: the documented creation defaults as generally known; no offline source states them).

## 4. Security groups

### 4.1 Creating

- A name is up to 255 characters of `a-z`, `A-Z`, `0-9`, space and `._-:/()#,@[]+=&;{}!$*`, does not start with `sg-`, and is unique within the VPC without regard to case. A description has the same length and characters (model, `CreateSecurityGroupRequest`).
- `VpcId` is "Required for a nondefault VPC" (model): without one the group is in the default VPC.
- A new group allows all outbound IPv4 traffic with one rule, `-1` to `0.0.0.0/0`, and no inbound traffic (tf-source: the provider's revoke must succeed, finding 2). The matching IPv6 rule exists only in a VPC with an IPv6 block (inferred from the provider tolerating its absence); no VPC here has one.
- `default` cannot be the name of a new group, since every VPC has one (inferred). The error is UNVERIFIED (EC2-01): understudy answers `InvalidParameterValue`, `Cannot use reserved security group name: default`. Another casing, such as `Default`, answers `InvalidGroup.Duplicate`, which follows from names being unique without regard to case; whether AWS treats it as the reserved name instead is part of the same case.

### 4.2 Rules

- A permission names a protocol, a port range and any number of peers, and becomes one rule per peer, each with its own `sgr-` id (cli, `authorize-security-group-ingress` example 3).
- `tcp`, `udp` and `icmp` need a port range; `icmpv6` may leave it out, for all types; any other number, and `-1`, covers all ports "regardless of any port range you specify" (model, `IpPermission`). A stored rule then reports ports -1 to -1 (cli). `all` is another spelling of `-1` (cli, example 8). Numbers 1, 6, 17 and 58 read back as names (inferred from the model's list of names).
- `DescribeSecurityGroups` groups rules by protocol and ports, and leaves the ports out for `-1` (cli).
- AWS clears a CIDR block's host bits: `100.68.0.18/18` is stored as `100.68.0.0/18`, and adding either form again is a duplicate (model, `IpRange`). The error is `InvalidPermission.Duplicate` (tf-source, `errors.go`, which names the code and not the case). Two rules that differ only in description are duplicates (inferred).
- A description has up to 255 characters of the same set as a name (model).
- The group a permission names must be in the same VPC or a peered one (cli: "The source group must be in the same VPC or in a peer VPC"). understudy has no peering: a group it does not hold is `InvalidGroup.NotFound` (inferred), and a permission that names another account or a peering connection answers 501. For a group of another VPC of the account it answers `InvalidGroup.NotFound` too, which is UNVERIFIED (EC2-03).
- Inbound calls also take a single rule in top-level members, `IpProtocol`, `FromPort`, `ToPort` and `CidrIp` (model). The outbound calls carry the same members as "Not supported. Use IP permissions instead." (model), so understudy refuses them there; the error is inferred.
- Revoking takes rule ids or permissions, whose values must match exactly but for the description. For a permission the group does not have, the default VPC answers success and lists it in `UnknownIpPermissions`; any other VPC answers `InvalidPermission.NotFound` and revokes nothing (model, `RevokeSecurityGroupIngress`; the egress text states only the first half, and the provider relies on the second, finding 2). Ports sent with protocol `-1` are ignored: finding 2 shows ports 0 to 0 ignored for a new group's egress rule, and a comment in the provider says AWS "won't store any ports for the rule, but also won't error if the user specifies ports other than '0'" (tf-source, `expandIPPerms` in `vpc_security_group.go`), without saying whether that covers a revoke. That it holds for every such rule and any ports is UNVERIFIED (EC2-02).
- `ModifySecurityGroupRules` replaces the rule and answers `Return` `true` (cli). A call without a description is taken to clear it (inferred).

### 4.3 Deleting

- AWS refuses with `DependencyViolation` a group that an instance or network interface uses or that another group's rule references (model, `DeleteSecurityGroup`). The provider retries `InvalidGroup.InUse` alike (finding 4), so AWS has sent that code too (inferred). understudy models no network interface and never answers it: this is a decision of issue #49, disclosed on the differences page. A rule that referenced the deleted group stays and still names it.
- A default group answers `CannotDelete` (inferred; the code is in no offline source).
- The answer is `Return` `true` and the `GroupId` (cli).

### 4.4 Tags and IAM

- A resource has at most 50 tags (model, `CreateTags`); a key has up to 127 characters and a value up to 256, and a key does not start with `aws:` (model, `Tag`). `DeleteTags` with a value removes the tag only if it has that value, with a key alone whatever its value, and without tags all of them (model).
- `CreateSecurityGroup` and the two authorize calls may also need `ec2:CreateTags` (`third_party/aws-service-reference/actions.json` lists it among the actions that authorize them). That they need it only when they tag what they create is inferred.
- understudy authorizes `CreateSecurityGroup` on `security-group/*` and the VPC, and the tags of new rules on `security-group-rule/*`, since neither has an id yet. The resource types are inferred: no source here lists them. A policy understudy renders names both types with `*`, so it holds for a run that mints other ids.
- Tags of a VPC or subnet come from the configuration, so changing them answers 501.
- `DescribeTags` lists one item per tag, with the resource's id and type (model; cli, `describe-tags`). An id in its filter that nothing has gives an empty list (inferred: a filter selects, it does not name).

## 5. Error codes

The model declares no error shapes for EC2: every code below is added by `codegen/overlays/ec2.json`. All answer 400 unless stated, and no status is recorded.

| Code | When | Source |
|---|---|---|
| `InvalidGroup.NotFound`, `InvalidPermission.NotFound`, `InvalidPermission.Duplicate`, `InvalidSecurityGroupRuleId.NotFound`, `InvalidVpcID.NotFound`, `InvalidSubnetID.NotFound`, `InvalidNetworkInterfaceID.NotFound` | the id or rule is unknown, or already there | tf-source, `errors.go`: codes the provider matches on or passes through; `InvalidPermission.NotFound` also in the model |
| `InvalidGroup.Duplicate`, `InvalidGroupId.Malformed`, `InvalidID`, `InvalidParameterValue`, `InvalidParameterCombination`, `MissingParameter`, `TagLimitExceeded` | as named; `InvalidID` for a tag call on something that is no taggable id | moto |
| `CannotDelete`, `InvalidNextToken` | a default group; a page token understudy did not issue | inferred |
| `DryRunOperation` (412) | `DryRun` and the call is allowed | model for the code; the status is inferred from moto |
| `UnauthorizedOperation` (403) | the caller lacks the permission | model for the code |
| `RequestLimitExceeded` (503) | an injected throttle | inferred |
| `NotImplemented` (501) | understudy's own: an operation, member or filter it does not have | not AWS's |

Texts follow moto's where it has one and are understudy's otherwise. A permission of the wrong form answers `InvalidParameterValue`, or `MissingParameter` when a part of it is absent (inferred).

## 6. Filters and paging

- Filters are joined with and, the values of one with or (model, `Filter`). `*` and `?` are wildcards, a backslash escapes them, and values are case-sensitive (inferred; cli uses `*test*`).
- The filters of each listing are those its request documents (model). Subnets take `availabilityZone`, `availabilityZoneId`, `cidr`, `cidrBlock` and `defaultForAz` beside the hyphenated names (model); VPCs take `isDefault` (section 2).
- Filters on rules may each be met by a different rule of the group (model, `DescribeSecurityGroupsRequest`).
- An unknown filter is `InvalidParameterValue`, `The filter '<name>' is invalid` (inferred). A documented filter over something understudy does not hold (`dhcp-options-id`, `group-long-name`) answers 501, since an empty list would be a wrong answer.
- `MaxResults` is 5 to 1000 for `DescribeVpcs`, `DescribeSubnets`, `DescribeSecurityGroups` and `DescribeSecurityGroupRules` (model). `DescribeTags` has the same range in its documentation only ("This value can be between 5 and 1000", model), so `codegen/overlays/ec2.json` adds it. How AWS answers a value out of range is UNVERIFIED (EC2-04); understudy refuses it with `InvalidParameterValue`, as it does every constraint of the model. Without `MaxResults` "all items are returned" (model, the two security group listings); understudy does the same for the others (inferred).

## 7. Lambda's VpcId

`VpcConfigResponse` of the Lambda model has a `VpcId`, "The ID of the VPC". Lambda takes only subnet and security group ids in `VpcConfig`, so AWS finds the VPC from the subnets (inferred). understudy reports it when it holds every subnet the function names and all are in one VPC, and leaves it out otherwise. AWS refuses a subnet that does not exist; understudy accepts it, so a stack with made-up ids that applied before EC2 was emulated still does. Both are decisions of issue #49.

A function's `vpc_config` re-plans empty with either answer (tf-observed).

## 8. Unverified, and what understudy does

| Case | Question | Now | Calls that record it |
|---|---|---|---|
| EC2-01 | What `CreateSecurityGroup` answers for the name `default`, and for another casing (4.1) | `InvalidParameterValue`; for `Default`, `InvalidGroup.Duplicate` (switch `ec2.group.reserved-name`) | `create-security-group` with `default`, then `Default`, in the default VPC and in another. The code to check first is `InvalidGroup.Reserved`, remembered from EC2's published error list; no source here holds it, so understudy does not send it |
| EC2-02 | Whether revoking `-1` ignores the ports sent with it (4.2) | yes (switch `ec2.revoke.all-protocols-ports`) | authorize `-1` to a block, then revoke it with ports 80 to 80, in the default VPC and in another |
| EC2-03 | What a rule that names a group of an unpeered VPC of the account answers (4.2) | `InvalidGroup.NotFound` (switch `ec2.rule.other-vpc-group`) | `authorize-security-group-ingress` and `modify-security-group-rules` naming such a group |
| EC2-04 | What `MaxResults` outside 5 to 1000 answers (6) | `InvalidParameterValue` (switch `ec2.paging.max-results-range`) | each of the five listings with 4 and with 1001 |
| EC2-05 | The status and text of every error in section 5 | 400 and moto's text, or understudy's | one call per code |
| EC2-06 | Whether AWS lists all other attributes of a default group and of a new group as 3.2 and 4.1 have them | as written there | `describe-security-groups` and `describe-security-group-rules` on both |
| EC2-07 | What `DescribeNetworkInterfaces` answers to an unknown filter | an empty list: filters are not read, since no interface exists | the call with a made-up filter name |

None of the calls costs anything.
