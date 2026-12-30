"""EC2 (docs/research/ec2.md): the default VPC and its subnets, a security group and
its rules through their life, and a 501 botocore reads from EC2's error shape. boto3
speaks ec2Query to EC2, which no other service does (ADR 0021)."""

from __future__ import annotations

from collections.abc import Callable
from typing import Any

import pytest

from support import raises, status_of, uniq


@pytest.fixture(scope="module")
def ec2(make_client: Callable[..., Any]) -> Any:
    return make_client("ec2")


@pytest.fixture
def group(ec2: Any, cleanup: Any) -> str:
    created = ec2.create_security_group(GroupName=uniq("group"), Description="boto3 suite")
    cleanup.add(ec2.delete_security_group, GroupId=created["GroupId"])
    return created["GroupId"]


def test_default_vpc(ec2: Any) -> None:
    """A default VPC is a /16 with a /20 default subnet per zone (ec2.md 3.2)."""
    (vpc,) = ec2.describe_vpcs(Filters=[{"Name": "is-default", "Values": ["true"]}])["Vpcs"]
    assert vpc["CidrBlock"] == "172.31.0.0/16"
    assert vpc["State"] == "available"
    subnets = ec2.describe_subnets(Filters=[{"Name": "vpc-id", "Values": [vpc["VpcId"]]}])["Subnets"]
    assert subnets
    assert all(s["DefaultForAz"] and s["CidrBlock"].endswith("/20") for s in subnets)
    zones = {z["ZoneName"] for z in ec2.describe_availability_zones()["AvailabilityZones"]}
    assert {s["AvailabilityZone"] for s in subnets} <= zones
    hostnames = ec2.describe_vpc_attribute(VpcId=vpc["VpcId"], Attribute="enableDnsHostnames")
    assert hostnames["EnableDnsHostnames"] == {"Value": True}


def test_new_group_allows_all_out(ec2: Any, group: str) -> None:
    """Without a VpcId a group is in the default VPC, and it starts with the one egress
    rule Terraform revokes (ec2.md 4.1)."""
    (got,) = ec2.describe_security_groups(GroupIds=[group])["SecurityGroups"]
    (vpc,) = ec2.describe_vpcs(Filters=[{"Name": "is-default", "Values": ["true"]}])["Vpcs"]
    assert got["VpcId"] == vpc["VpcId"]
    assert got["IpPermissions"] == []
    (egress,) = got["IpPermissionsEgress"]
    assert egress["IpProtocol"] == "-1"
    assert [r["CidrIp"] for r in egress["IpRanges"]] == ["0.0.0.0/0"]
    assert "FromPort" not in egress


def test_rule_life(ec2: Any, group: str) -> None:
    """One rule per peer, CIDR blocks without host bits, a duplicate refused, a rule
    changed in place and revoked by id (ec2.md 4.2)."""
    permission = {
        "IpProtocol": "tcp",
        "FromPort": 443,
        "ToPort": 443,
        "IpRanges": [{"CidrIp": "100.68.0.18/18", "Description": "office"}],
        "UserIdGroupPairs": [{"GroupId": group}],
    }
    rules = ec2.authorize_security_group_ingress(GroupId=group, IpPermissions=[permission])["SecurityGroupRules"]
    assert len({r["SecurityGroupRuleId"] for r in rules}) == 2
    (block,) = [r for r in rules if "CidrIpv4" in r]
    assert block["CidrIpv4"] == "100.68.0.0/18"
    with raises("InvalidPermission.Duplicate"):
        ec2.authorize_security_group_ingress(GroupId=group, IpPermissions=[permission])

    rule_id = block["SecurityGroupRuleId"]
    ec2.modify_security_group_rules(
        GroupId=group,
        SecurityGroupRules=[
            {
                "SecurityGroupRuleId": rule_id,
                "SecurityGroupRule": {"IpProtocol": "tcp", "FromPort": 80, "ToPort": 80, "CidrIpv4": "10.0.0.0/8"},
            }
        ],
    )
    (changed,) = ec2.describe_security_group_rules(SecurityGroupRuleIds=[rule_id])["SecurityGroupRules"]
    assert (changed["FromPort"], changed["CidrIpv4"]) == (80, "10.0.0.0/8")

    ec2.revoke_security_group_ingress(GroupId=group, SecurityGroupRuleIds=[rule_id])
    with raises("InvalidSecurityGroupRuleId.NotFound"):
        ec2.describe_security_group_rules(SecurityGroupRuleIds=[rule_id])


def test_tags_filter_groups(ec2: Any, group: str) -> None:
    """A tag set on a group finds it (ec2.md 4.4, 6)."""
    value = uniq("tag")
    ec2.create_tags(Resources=[group], Tags=[{"Key": "suite", "Value": value}])
    found = ec2.describe_security_groups(Filters=[{"Name": "tag:suite", "Values": [value]}])["SecurityGroups"]
    assert [g["GroupId"] for g in found] == [group]
    tags = ec2.describe_tags(Filters=[{"Name": "resource-id", "Values": [group]}])["Tags"]
    assert tags == [{"ResourceType": "security-group", "ResourceId": group, "Key": "suite", "Value": value}]


def test_deleted_group_is_not_found(ec2: Any) -> None:
    """The code Terraform waits for after a delete (ec2.md 2)."""
    gone = ec2.create_security_group(GroupName=uniq("group"), Description="boto3 suite")["GroupId"]
    ec2.delete_security_group(GroupId=gone)
    with raises("InvalidGroup.NotFound"):
        ec2.describe_security_groups(GroupIds=[gone])


@pytest.mark.parametrize(
    ("operation", "arguments"),
    [
        ("create_vpc", {"CidrBlock": "10.0.0.0/16"}),
        ("create_subnet", {"VpcId": "vpc-1a2b3c4d", "CidrBlock": "10.0.1.0/24"}),
        ("describe_instances", {}),
    ],
)
def test_unimplemented_operations_say_so(ec2: Any, operation: str, arguments: dict[str, str]) -> None:
    """understudy's own 501, whose message botocore finds only in EC2's error shape."""
    with raises("NotImplemented") as info:
        getattr(ec2, operation)(**arguments)
    assert status_of(info.value) == 501
    assert "understudy does not implement" in info.value.response["Error"]["Message"]
