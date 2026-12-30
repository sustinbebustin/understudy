#!/usr/bin/env bash
# EC2: the default VPC and its subnets, a security group and its rules through
# their life, tags, and the 501 of what understudy does not bind. The CLI
# speaks ec2Query to EC2, which no other service does (ADR 0021).
# Arbiter: docs/research/ec2.md.

# ec2_group: create a security group in the default VPC. Sets SG_ID and
# SG_NAME, which may not start with sg- (ec2.md 4.1).
ec2_group() {
  SG_NAME=$(new_name group)
  aws_ok ec2 create-security-group --group-name "$SG_NAME" --description "aws-cli suite"
  SG_ID=$(jqv '.GroupId')
  assert_match '^sg-[0-9a-f]{17}$' "$SG_ID" "GroupId"
}

# ec2_default_vpc: print the id of the default VPC.
ec2_default_vpc() {
  aws_ok ec2 describe-vpcs --filters Name=is-default,Values=true
  jqv '.Vpcs[0].VpcId'
}

# ec2.md 3.2: a /16 with a /20 default subnet in each zone.
test_ec2_default_vpc_and_subnets() {
  local vpc zones
  aws_ok ec2 describe-vpcs --filters Name=is-default,Values=true
  assert_jq '.Vpcs | length' 1
  assert_jq '.Vpcs[0].CidrBlock' 172.31.0.0/16
  assert_jq '.Vpcs[0].State' available
  vpc=$(jqv '.Vpcs[0].VpcId')
  aws_ok ec2 describe-availability-zones
  zones=$(jqv '[.AvailabilityZones[].ZoneName] | sort | join(" ")')
  aws_ok ec2 describe-subnets --filters "Name=vpc-id,Values=$vpc"
  assert_jq '[.Subnets[].AvailabilityZone] | sort | join(" ")' "$zones"
  assert_jq_true '.Subnets | all(.DefaultForAz and (.CidrBlock | endswith("/20")))'
  aws_ok ec2 describe-vpc-attribute --vpc-id "$vpc" --attribute enableDnsHostnames
  assert_jq '.EnableDnsHostnames.Value' true
}

# ec2.md 4.1: without a VPC id a group is in the default VPC, and it starts
# with the one egress rule Terraform revokes. A second group of the name is
# refused.
test_ec2_new_group_allows_all_out() {
  local vpc
  vpc=$(ec2_default_vpc)
  ec2_group
  aws_ok ec2 describe-security-groups --group-ids "$SG_ID"
  assert_jq '.SecurityGroups[0].GroupName' "$SG_NAME"
  assert_jq '.SecurityGroups[0].VpcId' "$vpc"
  assert_jq '.SecurityGroups[0].IpPermissions | length' 0
  assert_jq '.SecurityGroups[0].IpPermissionsEgress | length' 1
  assert_jq '.SecurityGroups[0].IpPermissionsEgress[0].IpProtocol' -1
  assert_jq '.SecurityGroups[0].IpPermissionsEgress[0].IpRanges[0].CidrIp' 0.0.0.0/0
  assert_jq '.SecurityGroups[0].IpPermissionsEgress[0] | has("FromPort")' false
  aws_error InvalidGroup.Duplicate 400 ec2 create-security-group --group-name "$SG_NAME" --description again
  aws_ok ec2 delete-security-group --group-id "$SG_ID"
}

# ec2.md 4.2: a CIDR block is held without host bits, a duplicate is refused,
# and a rule is changed in place and revoked by its id.
test_ec2_rule_life() {
  local rule
  ec2_group
  aws_ok ec2 authorize-security-group-ingress --group-id "$SG_ID" --protocol tcp --port 443 --cidr 100.68.0.18/18
  assert_jq '.SecurityGroupRules | length' 1
  assert_jq '.SecurityGroupRules[0].CidrIpv4' 100.68.0.0/18
  rule=$(jqv '.SecurityGroupRules[0].SecurityGroupRuleId')
  assert_match '^sgr-[0-9a-f]{17}$' "$rule" "SecurityGroupRuleId"
  aws_error InvalidPermission.Duplicate 400 ec2 authorize-security-group-ingress --group-id "$SG_ID" \
    --protocol tcp --port 443 --cidr 100.68.0.0/18

  aws_ok ec2 modify-security-group-rules --group-id "$SG_ID" \
    --security-group-rules "SecurityGroupRuleId=$rule,SecurityGroupRule={IpProtocol=tcp,FromPort=80,ToPort=80,CidrIpv4=10.0.0.0/8}"
  aws_ok ec2 describe-security-group-rules --security-group-rule-ids "$rule"
  assert_jq '.SecurityGroupRules[0] | "\(.FromPort) \(.CidrIpv4) \(.IsEgress)"' '80 10.0.0.0/8 false'

  aws_ok ec2 revoke-security-group-ingress --group-id "$SG_ID" --security-group-rule-ids "$rule"
  aws_error InvalidSecurityGroupRuleId.NotFound 400 ec2 describe-security-group-rules --security-group-rule-ids "$rule"
  aws_ok ec2 delete-security-group --group-id "$SG_ID"
}

# ec2.md 4.1: revoking the first egress rule, as Terraform does, leaves none.
test_ec2_revoke_the_default_egress_rule() {
  ec2_group
  aws_ok ec2 revoke-security-group-egress --group-id "$SG_ID" \
    --ip-permissions 'IpProtocol=-1,IpRanges=[{CidrIp=0.0.0.0/0}]'
  aws_ok ec2 describe-security-groups --group-ids "$SG_ID"
  assert_jq '.SecurityGroups[0].IpPermissionsEgress | length' 0
  aws_ok ec2 delete-security-group --group-id "$SG_ID"
}

# ec2.md 4.4, 6: a tag set on a group finds it, and does not once removed.
test_ec2_tags_filter_groups() {
  local value
  value=$(new_name tag)
  ec2_group
  aws_ok ec2 create-tags --resources "$SG_ID" --tags "Key=suite,Value=$value"
  aws_ok ec2 describe-security-groups --filters "Name=tag:suite,Values=$value"
  assert_jq '[.SecurityGroups[].GroupId] | join(" ")' "$SG_ID"
  aws_ok ec2 describe-tags --filters "Name=resource-id,Values=$SG_ID"
  assert_jq '[.Tags[] | "\(.ResourceType) \(.ResourceId) \(.Key)=\(.Value)"] | join(" ")' "security-group $SG_ID suite=$value"
  aws_ok ec2 delete-tags --resources "$SG_ID" --tags Key=suite
  aws_ok ec2 describe-security-groups --filters "Name=tag:suite,Values=$value"
  assert_jq '.SecurityGroups | length' 0
  aws_ok ec2 delete-security-group --group-id "$SG_ID"
}

# ec2.md 2: the code Terraform waits for after a delete.
test_ec2_deleted_group_is_not_found() {
  ec2_group
  aws_ok ec2 delete-security-group --group-id "$SG_ID"
  aws_error InvalidGroup.NotFound 400 ec2 describe-security-groups --group-ids "$SG_ID"
}

# The CLI finds understudy's own 501 only in EC2's error shape (ADR 0021).
test_ec2_unimplemented_operations_say_so() {
  aws_error NotImplemented 501 ec2 create-vpc --cidr-block 10.0.0.0/16
  aws_error_message_contains "understudy does not implement"
  aws_error NotImplemented 501 ec2 describe-instances
  aws_error_message_contains "understudy does not implement"
}
