// ECR over awsJson1_1, through @aws-sdk/client-ecr.
// Expected behavior: docs/research/ecr.md. Message texts are not recorded, so
// the tests read error names only.

import { afterAll, describe, expect, test } from "bun:test";
import {
  BatchGetImageCommand,
  CreateRepositoryCommand,
  DeleteLifecyclePolicyCommand,
  DeleteRepositoryCommand,
  DeleteRepositoryPolicyCommand,
  DescribeImagesCommand,
  DescribeRepositoriesCommand,
  ECRClient,
  GetAuthorizationTokenCommand,
  GetLifecyclePolicyCommand,
  GetRepositoryPolicyCommand,
  ListTagsForResourceCommand,
  paginateDescribeRepositories,
  PutImageScanningConfigurationCommand,
  PutImageTagMutabilityCommand,
  PutLifecyclePolicyCommand,
  type Repository,
  SetRepositoryPolicyCommand,
  TagResourceCommand,
  UntagResourceCommand,
} from "@aws-sdk/client-ecr";
import { clientConfig, defaultAccount, region } from "../support/env";
import { expectFailure, parseJson, uniq } from "../support/helpers";

const ecr = new ECRClient(clientConfig());

const pullPolicy = {
  Version: "2012-10-17",
  Statement: [
    {
      Sid: "LambdaPull",
      Effect: "Allow",
      Principal: { Service: "lambda.amazonaws.com" },
      Action: ["ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"],
    },
  ],
};
const lifecyclePolicy = {
  rules: [
    {
      rulePriority: 1,
      selection: { tagStatus: "any", countType: "imageCountMoreThan", countNumber: 10 },
      action: { type: "expire" },
    },
  ],
};

const created: string[] = [];

afterAll(async () => {
  // A repository its own test deleted is already gone.
  await Promise.allSettled(created.map((repositoryName) => ecr.send(new DeleteRepositoryCommand({ repositoryName, force: true }))));
});

async function makeRepository(): Promise<{ name: string; arn: string; repository: Repository | undefined }> {
  const name = `${uniq("ecr")}/app`;
  const { repository } = await ecr.send(
    new CreateRepositoryCommand({ repositoryName: name, tags: [{ Key: "team", Value: "orders" }] }),
  );
  created.push(name);
  return { name, arn: repository?.repositoryArn ?? "", repository };
}

describe("ECR repositories", () => {
  test("CreateRepository returns AWS's ARN and URI forms and defaults (ecr.md 2.2, 3.2)", async () => {
    const { name, repository } = await makeRepository();
    expect(repository).toMatchObject({
      repositoryName: name,
      registryId: defaultAccount,
      repositoryArn: `arn:aws:ecr:${region}:${defaultAccount}:repository/${name}`,
      repositoryUri: `${defaultAccount}.dkr.ecr.${region}.amazonaws.com/${name}`,
      imageTagMutability: "MUTABLE",
      imageScanningConfiguration: { scanOnPush: false },
      encryptionConfiguration: { encryptionType: "AES256" },
    });
    expect(repository?.createdAt).toBeInstanceOf(Date);
  });

  test("CreateRepository on an existing name fails RepositoryAlreadyExistsException", async () => {
    const { name } = await makeRepository();
    await expectFailure(ecr.send(new CreateRepositoryCommand({ repositoryName: name })), { name: "RepositoryAlreadyExistsException" });
  });

  test("the scanning and tag mutability settings read back through the paginator (ecr.md 5)", async () => {
    const { name, repository } = await makeRepository();
    await ecr.send(new PutImageScanningConfigurationCommand({ repositoryName: name, imageScanningConfiguration: { scanOnPush: true } }));
    await ecr.send(new PutImageTagMutabilityCommand({ repositoryName: name, imageTagMutability: "IMMUTABLE" }));

    const found: Repository[] = [];
    for await (const page of paginateDescribeRepositories({ client: ecr, pageSize: 1 }, {})) {
      found.push(...(page.repositories ?? []).filter((r) => r.repositoryName === name));
    }
    expect(found).toHaveLength(1);
    expect(found[0]).toMatchObject({
      imageScanningConfiguration: { scanOnPush: true },
      imageTagMutability: "IMMUTABLE",
      createdAt: repository?.createdAt,
    });
  });

  test("tags are added, removed and listed by ARN (ecr.md 4)", async () => {
    const { arn } = await makeRepository();
    await ecr.send(new TagResourceCommand({ resourceArn: arn, tags: [{ Key: "stage", Value: "dev" }] }));
    await ecr.send(new UntagResourceCommand({ resourceArn: arn, tagKeys: ["team"] }));
    const { tags } = await ecr.send(new ListTagsForResourceCommand({ resourceArn: arn }));
    expect(tags).toEqual([{ Key: "stage", Value: "dev" }]);
  });

  test("DeleteRepository returns the repository, which is then not found (ecr.md 3.4)", async () => {
    const { name, arn } = await makeRepository();
    const deleted = await ecr.send(new DeleteRepositoryCommand({ repositoryName: name }));
    expect(deleted.repository).toMatchObject({ repositoryName: name, repositoryArn: arn });
    await expectFailure(ecr.send(new DescribeRepositoriesCommand({ repositoryNames: [name] })), { name: "RepositoryNotFoundException" });
  });
});

describe("ECR policies", () => {
  test("a repository policy is absent, set, read back and deleted (ecr.md 6)", async () => {
    const { name: repositoryName } = await makeRepository();
    const get = () => ecr.send(new GetRepositoryPolicyCommand({ repositoryName }));

    await expectFailure(get(), { name: "RepositoryPolicyNotFoundException" });
    await ecr.send(new SetRepositoryPolicyCommand({ repositoryName, policyText: JSON.stringify(pullPolicy) }));
    expect(parseJson((await get()).policyText ?? "")).toEqual(pullPolicy);
    await ecr.send(new DeleteRepositoryPolicyCommand({ repositoryName }));
    await expectFailure(get(), { name: "RepositoryPolicyNotFoundException" });
  });

  test("a lifecycle policy is absent, put, read back and deleted (ecr.md 7)", async () => {
    const { name: repositoryName } = await makeRepository();
    const get = () => ecr.send(new GetLifecyclePolicyCommand({ repositoryName }));

    await expectFailure(get(), { name: "LifecyclePolicyNotFoundException" });
    await ecr.send(new PutLifecyclePolicyCommand({ repositoryName, lifecyclePolicyText: JSON.stringify(lifecyclePolicy) }));
    expect(parseJson((await get()).lifecyclePolicyText ?? "")).toEqual(lifecyclePolicy);
    await ecr.send(new DeleteLifecyclePolicyCommand({ repositoryName }));
    await expectFailure(get(), { name: "LifecyclePolicyNotFoundException" });
  });
});

describe("ECR images", () => {
  test("DescribeImages of an empty repository lists no image (ecr.md 8)", async () => {
    const { name } = await makeRepository();
    const { imageDetails } = await ecr.send(new DescribeImagesCommand({ repositoryName: name }));
    expect(imageDetails).toEqual([]);
  });

  test("DescribeImages of a missing repository fails RepositoryNotFoundException (ecr.md 8)", async () => {
    await expectFailure(ecr.send(new DescribeImagesCommand({ repositoryName: uniq("ecr-absent") })), { name: "RepositoryNotFoundException" });
  });

  // There is no registry, so what a pull or a login asks for stays unbound (ecr.md 11.1).
  test("BatchGetImage and GetAuthorizationToken answer NotImplemented", async () => {
    const { name } = await makeRepository();
    await expectFailure(ecr.send(new BatchGetImageCommand({ repositoryName: name, imageIds: [{ imageTag: "latest" }] })), {
      name: "NotImplemented",
      status: 501,
    });
    await expectFailure(ecr.send(new GetAuthorizationTokenCommand({})), { name: "NotImplemented", status: 501 });
  });
});
