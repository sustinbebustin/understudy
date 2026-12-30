// EC2 over ec2Query, which no other service speaks (ADR 0021), through
// @aws-sdk/client-ec2.
// Expected behavior: docs/research/ec2.md.

import { afterAll, describe, expect, test } from "bun:test";
import {
  AuthorizeSecurityGroupIngressCommand,
  CreateSecurityGroupCommand,
  CreateSubnetCommand,
  CreateTagsCommand,
  CreateVpcCommand,
  DeleteSecurityGroupCommand,
  DeleteTagsCommand,
  DescribeAvailabilityZonesCommand,
  DescribeInstancesCommand,
  DescribeSecurityGroupRulesCommand,
  DescribeSecurityGroupsCommand,
  DescribeSubnetsCommand,
  DescribeTagsCommand,
  DescribeVpcAttributeCommand,
  DescribeVpcsCommand,
  EC2Client,
  ModifySecurityGroupRulesCommand,
  RevokeSecurityGroupEgressCommand,
  RevokeSecurityGroupIngressCommand,
  type SecurityGroup,
  type Vpc,
} from "@aws-sdk/client-ec2";
import { clientConfig } from "../support/env";
import { expectFailure, uniq } from "../support/helpers";

const ec2 = new EC2Client(clientConfig());

const created: string[] = [];

afterAll(async () => {
  // A group its own test deleted is already gone.
  await Promise.allSettled(created.map((GroupId) => ec2.send(new DeleteSecurityGroupCommand({ GroupId }))));
});

async function makeGroup(): Promise<{ id: string; name: string }> {
  const name = uniq("group");
  const { GroupId } = await ec2.send(new CreateSecurityGroupCommand({ GroupName: name, Description: "js suite" }));
  if (GroupId === undefined) throw new Error("CreateSecurityGroup returned no GroupId");
  created.push(GroupId);
  return { id: GroupId, name };
}

async function defaultVpc(): Promise<Vpc | undefined> {
  const { Vpcs } = await ec2.send(new DescribeVpcsCommand({ Filters: [{ Name: "is-default", Values: ["true"] }] }));
  expect(Vpcs).toHaveLength(1);
  return Vpcs?.[0];
}

async function describeGroup(id: string): Promise<SecurityGroup | undefined> {
  const { SecurityGroups } = await ec2.send(new DescribeSecurityGroupsCommand({ GroupIds: [id] }));
  expect(SecurityGroups).toHaveLength(1);
  return SecurityGroups?.[0];
}

describe("EC2 default VPC", () => {
  test("is a /16 with a /20 default subnet in each zone (ec2.md 3.2)", async () => {
    const vpc = await defaultVpc();
    expect(vpc).toMatchObject({ CidrBlock: "172.31.0.0/16", State: "available", IsDefault: true });

    const { AvailabilityZones = [] } = await ec2.send(new DescribeAvailabilityZonesCommand({}));
    const { Subnets = [] } = await ec2.send(
      new DescribeSubnetsCommand({ Filters: [{ Name: "vpc-id", Values: [vpc?.VpcId ?? ""] }] }),
    );
    expect(Subnets.length).toBeGreaterThan(0);
    expect(Subnets.map((s) => s.AvailabilityZone).sort()).toEqual(AvailabilityZones.map((z) => z.ZoneName).sort());
    for (const subnet of Subnets) {
      expect(subnet).toMatchObject({ DefaultForAz: true, CidrBlock: expect.stringMatching(/\/20$/) });
    }
  });

  test("has DNS host names on", async () => {
    const vpc = await defaultVpc();
    const { EnableDnsHostnames } = await ec2.send(
      new DescribeVpcAttributeCommand({ VpcId: vpc?.VpcId, Attribute: "enableDnsHostnames" }),
    );
    expect(EnableDnsHostnames).toEqual({ Value: true });
  });
});

describe("EC2 security groups", () => {
  test("a new group is in the default VPC and allows all outbound traffic (ec2.md 4.1)", async () => {
    const { id, name } = await makeGroup();
    expect(id).toMatch(/^sg-[0-9a-f]{17}$/);

    const group = await describeGroup(id);
    expect(group).toMatchObject({ GroupName: name, Description: "js suite", VpcId: (await defaultVpc())?.VpcId });
    expect(group?.IpPermissions ?? []).toEqual([]);
    expect(group?.IpPermissionsEgress).toHaveLength(1);
    expect(group?.IpPermissionsEgress?.[0]).toMatchObject({ IpProtocol: "-1", IpRanges: [{ CidrIp: "0.0.0.0/0" }] });
    expect(group?.IpPermissionsEgress?.[0]?.FromPort).toBeUndefined();

    await expectFailure(ec2.send(new CreateSecurityGroupCommand({ GroupName: name, Description: "again" })), {
      name: "InvalidGroup.Duplicate",
      status: 400,
    });
  });

  test("the first egress rule is revoked as Terraform does (ec2.md 4.1)", async () => {
    const { id } = await makeGroup();
    await ec2.send(
      new RevokeSecurityGroupEgressCommand({
        GroupId: id,
        IpPermissions: [{ IpProtocol: "-1", IpRanges: [{ CidrIp: "0.0.0.0/0" }] }],
      }),
    );
    expect((await describeGroup(id))?.IpPermissionsEgress ?? []).toEqual([]);
  });

  test("a rule is authorized once, changed in place and revoked by id (ec2.md 4.2)", async () => {
    const { id } = await makeGroup();
    const IpPermissions = [
      {
        IpProtocol: "tcp",
        FromPort: 443,
        ToPort: 443,
        IpRanges: [{ CidrIp: "100.68.0.18/18", Description: "office" }],
        UserIdGroupPairs: [{ GroupId: id }],
      },
    ];
    const { SecurityGroupRules = [] } = await ec2.send(new AuthorizeSecurityGroupIngressCommand({ GroupId: id, IpPermissions }));
    expect(new Set(SecurityGroupRules.map((r) => r.SecurityGroupRuleId)).size).toBe(2);
    const block = SecurityGroupRules.find((r) => r.CidrIpv4 !== undefined);
    expect(block).toMatchObject({ CidrIpv4: "100.68.0.0/18", Description: "office", IsEgress: false });
    await expectFailure(ec2.send(new AuthorizeSecurityGroupIngressCommand({ GroupId: id, IpPermissions })), {
      name: "InvalidPermission.Duplicate",
      status: 400,
    });

    const ruleId = block?.SecurityGroupRuleId ?? "";
    expect(ruleId).toMatch(/^sgr-[0-9a-f]{17}$/);
    const describeRule = () => ec2.send(new DescribeSecurityGroupRulesCommand({ SecurityGroupRuleIds: [ruleId] }));
    await ec2.send(
      new ModifySecurityGroupRulesCommand({
        GroupId: id,
        SecurityGroupRules: [
          {
            SecurityGroupRuleId: ruleId,
            SecurityGroupRule: { IpProtocol: "tcp", FromPort: 80, ToPort: 80, CidrIpv4: "10.0.0.0/8" },
          },
        ],
      }),
    );
    expect((await describeRule()).SecurityGroupRules).toMatchObject([{ FromPort: 80, ToPort: 80, CidrIpv4: "10.0.0.0/8" }]);

    await ec2.send(new RevokeSecurityGroupIngressCommand({ GroupId: id, SecurityGroupRuleIds: [ruleId] }));
    await expectFailure(describeRule(), { name: "InvalidSecurityGroupRuleId.NotFound", status: 400 });
  });

  test("a tag finds its group until it is removed (ec2.md 4.4, 6)", async () => {
    const { id } = await makeGroup();
    const value = uniq("tag");
    const tagged = async () => {
      const { SecurityGroups = [] } = await ec2.send(
        new DescribeSecurityGroupsCommand({ Filters: [{ Name: "tag:suite", Values: [value] }] }),
      );
      return SecurityGroups.map((g) => g.GroupId);
    };
    await ec2.send(new CreateTagsCommand({ Resources: [id], Tags: [{ Key: "suite", Value: value }] }));
    expect(await tagged()).toEqual([id]);
    const { Tags } = await ec2.send(new DescribeTagsCommand({ Filters: [{ Name: "resource-id", Values: [id] }] }));
    expect(Tags).toEqual([{ ResourceType: "security-group", ResourceId: id, Key: "suite", Value: value }]);
    await ec2.send(new DeleteTagsCommand({ Resources: [id], Tags: [{ Key: "suite" }] }));
    expect(await tagged()).toEqual([]);
  });

  test("a deleted group is not found, which Terraform waits for (ec2.md 2)", async () => {
    const { id } = await makeGroup();
    await ec2.send(new DeleteSecurityGroupCommand({ GroupId: id }));
    await expectFailure(ec2.send(new DescribeSecurityGroupsCommand({ GroupIds: [id] })), {
      name: "InvalidGroup.NotFound",
      status: 400,
    });
  });
});

// understudy's own 501. The SDK reads its code and message only from EC2's
// error shape (ADR 0021).
describe("EC2 operations understudy does not implement", () => {
  const unimplemented = { name: "NotImplemented", status: 501 };

  test("CreateVpc", async () => {
    await expectFailure(ec2.send(new CreateVpcCommand({ CidrBlock: "10.0.0.0/16" })), {
      ...unimplemented,
      messageIncludes: "understudy does not implement ec2.CreateVpc",
    });
  });

  test("CreateSubnet", async () => {
    await expectFailure(ec2.send(new CreateSubnetCommand({ VpcId: "vpc-1a2b3c4d", CidrBlock: "10.0.1.0/24" })), {
      ...unimplemented,
      messageIncludes: "understudy does not implement ec2.CreateSubnet",
    });
  });

  test("DescribeInstances", async () => {
    await expectFailure(ec2.send(new DescribeInstancesCommand({})), {
      ...unimplemented,
      messageIncludes: "understudy does not implement ec2.DescribeInstances",
    });
  });
});
