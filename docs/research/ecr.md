# Amazon ECR control plane: primary-source research

Scope: the private-registry control plane of Amazon ECR that a Terraform configuration defining container-image Lambda functions needs: `CreateRepository`, `DescribeRepositories`, `DeleteRepository`, `ListTagsForResource`, `TagResource`, `UntagResource`, `PutImageScanningConfiguration`, `PutImageTagMutability`, `SetRepositoryPolicy`, `GetRepositoryPolicy`, `DeleteRepositoryPolicy`, `PutLifecyclePolicy`, `GetLifecyclePolicy`, `DeleteLifecyclePolicy`, and what `DescribeImages` answers for a repository that holds no image. Out of scope: the registry itself (layers, manifests, authorization tokens), ECR Public, replication, pull-through caches, scanning results and registry-level settings.

Researched 2026-12-29 and 2026-12-30 from sources already on disk: no AWS documentation page was fetched and no AWS call was made. Real AWS has not been recorded for ECR. That makes this note weaker than its neighbours on error texts and check order, and every such gap is marked and queued in section 12.

## 0. How to read this

Evidence tags, strongest first. Every claim carries its source inline.

| Tag | Meaning | Coverage label |
|---|---|---|
| [M] | Smithy model at `aws/api-models-aws` commit `1cfdfb4bb9ea858e65623e66d73af04bec353201`, vendored at `third_party/api-models-aws/models/ecr/service/2015-09-21/ecr-2015-09-21.json` (git blob `c6206dad99c32c4f683dddf06640ebeb430d5532`, sha256 `8fc7a50db3d1b84f5741a681e5a3716fc748eb231ce9a0828c180979bcaa50a5`, 455 043 bytes). Its documentation strings are AWS's API reference text. Shapes are cited by Smithy name. | `aws-doc` |
| [A] | The AWS Service Reference document of `ecr`, version `v1.5`, as derived in `third_party/aws-service-reference/actions.json` (sha256 of the document `9c5761b91b43f57bc03a3cc0dd839fef467e70c771724e5faa7568216803b6b7`). | `aws-doc` |
| [P] | AWS managed policy documents, vendored in `third_party/aws-managed-policies/policies.json`. | `aws-doc` |
| [B] | botocore's ECR model `service-2.json`, in older releases that carry another pattern for repository names. | `sdk-source` |
| [T] | `hashicorp/aws` provider v6.75.0, or v6.68.0 where section 10 says so: a string in the released linux_amd64 binary, or the calls it made against understudy, read from the journal. What the provider sends is a fact about the provider. | `sdk-source` |
| [I] | The triage of [issue 48](https://github.com/sustinbebustin/understudy/issues/48), which read the provider's v6.75.0 source. | `sdk-source` |
| [N] | Inference. The reasoning is given. | `inferred` |
| [K] | The author's recollection of what AWS answers, with no document or recording at hand. It is inference with a more specific guess, never proof. | `inferred` |

A statement resting only on [N] or [K] is marked **UNVERIFIED** and names the recording case of section 12 that settles it.

## 1. Findings that change the design

1. **No new wire protocol.** ECR is `awsJson1_1` [M] (section 2.1).
2. **`repositoryUri` is a name Lambda already looks up.** The registry's host is `<account>.dkr.ecr.<region>.amazonaws.com` [M], and understudy's Lambda resolves an image reference of that form in the local Docker image store, never by a pull. A function whose `image_uri` is built from the repository therefore needs only a repository that answers the right URI (section 2.2).
3. **The Terraform data source needs `DescribeImages`.** `data "aws_ecr_repository"` always calls it after `DescribeRepositories`, any error fails the read, and an empty list is accepted [I] (sections 8, 10).
4. **Every operation in scope declares `InvalidParameterException`, and only four declare `ValidationException`** [M]. A constraint violation is therefore answered with `InvalidParameterException`, unlike most awsJson services (section 2.4).
5. **A repository policy has no `Resource` element.** The model's own example shows a statement of `Sid`, `Effect`, `Principal` and `Action` only [M `GetRepositoryPolicy`], so a policy without one must be accepted (section 6).
6. **The model's lower bound on a lifecycle policy is 100 characters** [M `LifecyclePolicyText`], so `{"rules":[]}` is refused for its length before its content is looked at (section 7).

## 2. Wire protocol and identity

### 2.1 Protocol, target and signing

- Service shape `com.amazonaws.ecr#AmazonEC2ContainerRegistry_V20150921`, version `2015-09-21`, 58 operations, traits `aws.protocols#awsJson1_1`, `aws.auth#sigv4` with `name: "ecr"`, and `aws.api#service` with `sdkId: "ECR"`, `arnNamespace: "ecr"`, `endpointPrefix: "api.ecr"` and `cloudTrailEventSource: "ecr.amazonaws.com"` [M].
- awsJson1_1 fixes the request: `POST /`, `Content-Type: application/x-amz-json-1.1` and `X-Amz-Target: AmazonEC2ContainerRegistry_V20150921.<Operation>` ([wire-json-query.md](wire-json-query.md)).
- The signing name is `ecr` while the endpoint's host starts with `api.ecr` [M]; a service is told apart by its signing name, not by its host.
- With `sdkId` `ECR`, SDKs read `AWS_ENDPOINT_URL_ECR` ahead of `AWS_ENDPOINT_URL` ([sigv4-checksums-endpoints.md 5.1](sigv4-checksums-endpoints.md)).
- Timestamps (`createdAt`, `lastEvaluatedAt`) have no `timestampFormat` trait [M], so they are awsJson's epoch seconds.

### 2.2 ARN, registry and URI

- A repository's ARN is `arn:aws:ecr:<region>:<account>:repository/<name>`, the name with its slashes: the outputs of the model's `CreateRepository` example (`arn:aws:ecr:us-west-2:012345678901:repository/project-a/nginx-web-app`) and AWS's managed policies (`arn:aws:ecr:*:*:repository/*`) agree [M][P]. The documentation of `Repository$repositoryArn` leaves `repository/` out of its example; the outputs win.
- The registry id is the 12-digit account id [M `RegistryId`]. Every request that names a repository takes an optional `registryId`: "If you do not specify a registry, the default registry is assumed" [M].
- The registry's host is `aws_account_id.dkr.ecr.region.amazonaws.com` [M `AuthorizationData$proxyEndpoint`], and `repositoryUri` is "the URI for the repository", used "for container image push and pull operations" [M `Repository$repositoryUri`]: `<account>.dkr.ecr.<region>.amazonaws.com/<name>`, without a scheme or a tag.

### 2.3 Errors

The error shapes of the operations in scope, each with one member `message`, except that `KmsException` adds `kmsError` [M]:

| Shape | Operations |
|---|---|
| `InvalidParameterException` | all fifteen |
| `ServerException` (server fault) | all fifteen |
| `RepositoryNotFoundException` | all but `CreateRepository` |
| `RepositoryAlreadyExistsException`, `LimitExceededException` | `CreateRepository` |
| `RepositoryNotEmptyException` | `DeleteRepository` |
| `KmsException` | `CreateRepository`, `DeleteRepository` |
| `InvalidTagParameterException`, `TooManyTagsException` | `CreateRepository`, `TagResource`, `UntagResource` |
| `RepositoryPolicyNotFoundException` | `GetRepositoryPolicy`, `DeleteRepositoryPolicy` |
| `LifecyclePolicyNotFoundException` | `GetLifecyclePolicy`, `DeleteLifecyclePolicy` |
| `ValidationException` | `PutImageScanningConfiguration`, `PutLifecyclePolicy`, `GetLifecyclePolicy`, `DeleteLifecyclePolicy` |
| `ImageNotFoundException` | `DescribeImages` |

- **Status.** No client error shape but `ValidationException` (400) carries `smithy.api#httpError` [M], so each is Smithy's default for a client fault, 400, and `ServerException` 500.
- **Texts.** No source at hand quotes any of them, with one exception in section 6. The texts understudy sends are [K] and **UNVERIFIED** (ECR-01):

| Case | Text |
|---|---|
| missing repository | `The repository with name '<name>' does not exist in the registry with id '<account>'` |
| repository exists | `The repository with name '<name>' already exists in the registry with id '<account>'` |
| no repository policy | `Repository policy does not exist for the repository with name '<name>' in the registry with id '<account>'` |
| no lifecycle policy | `Lifecycle policy does not exist for the repository with name '<name>' in the registry with id '<account>'` |
| a refused parameter | `Invalid parameter at '<parameter>' failed to satisfy constraint: '<reason>'` |

### 2.4 Constraint violations

Every operation in scope declares `InvalidParameterException`, "The specified parameter is invalid. Review the available parameters for the API request", and only the four of the table above declare `ValidationException` [M]. So a value outside a model constraint is inferred to answer `InvalidParameterException` everywhere [N], **UNVERIFIED** (ECR-02). Its text is inferred to be the grammar other AWS services share ([error-matrix.md 4](error-matrix.md)) [N]. AWS's text for a repository name is recalled to be the last form of the table in 2.3, naming the regular expression [K]; since neither is sourced, understudy keeps the shared grammar. **UNVERIFIED** (ECR-02).

## 3. Repositories

### 3.1 Names

- 2 to 256 characters matching `^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(\/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$` [M `RepositoryName`]: lower-case letters and digits, in runs separated by one `.`, one or two `_`, or any number of `-`, in path components separated by one `/`.
- Older botocore releases carry `(?:[a-z0-9]+(?:[._-][a-z0-9]+)*/)*[a-z0-9]+(?:[._-][a-z0-9]+)*` [B], which refuses `a__b` and `a--b`. The model at the pin is the newer and wider one.
- The documentation says a name "must start with a letter" [M `CreateRepositoryRequest$repositoryName`]; the pattern accepts a digit. The pattern is followed. **UNVERIFIED** (ECR-02).
- A name is unique in its registry and region: `RepositoryAlreadyExistsException`, "The specified repository already exists in the specified registry" [M].

### 3.2 Creation and defaults

- `imageTagMutability` omitted is `MUTABLE` [M `CreateRepositoryRequest$imageTagMutability`].
- `imageScanningConfiguration.scanOnPush` omitted is `false` [M `ImageScanningConfiguration$scanOnPush`].
- With no encryption configuration, ECR encrypts with S3-managed keys, type `AES256` [M `EncryptionConfiguration`].
- With type `KMS` or `KMS_DSSE` and no `kmsKey`, "the default Amazon Web Services managed KMS key for Amazon ECR will be used"; the key may be given by alias, key id or ARN and must exist in the repository's region [M `EncryptionConfiguration$kmsKey`]. What `kmsKey` reads back as in either case is **UNVERIFIED** (ECR-03).
- The answer is the whole `Repository`: ARN, registry id, name, URI, `createdAt`, mutability with its exclusion filters, scanning and encryption [M]. That the three defaults are present in the answer, rather than left out, is inferred: Terraform reads each back [N]. **UNVERIFIED** (ECR-03).

### 3.3 Listing

- `DescribeRepositories` takes up to 100 names, or lists the whole registry [M `RepositoryNameList`, `DescribeRepositoriesRequest$repositoryNames`]. `maxResults` is 1 to 1000 and defaults to 100 [M `DescribeRepositoriesRequest$maxResults`].
- `nextToken` and `maxResults` "cannot be used when you specify repositories with repositoryNames" [M]. The error is inferred to be `InvalidParameterException`, the one parameter error the operation lists [N], and so is the error for a `nextToken` no listing returned [N]. **UNVERIFIED** (ECR-04).
- One missing name fails the whole call with `RepositoryNotFoundException`, since the output has no member for names not found [M][N]. **UNVERIFIED** (ECR-04).
- The order of a listing is not documented [M]. **UNVERIFIED** (ECR-04).

### 3.4 Deletion

- "If the repository isn't empty, you must either delete the contents of the repository or use the `force` option"; without it a repository that holds images answers `RepositoryNotEmptyException` [M `DeleteRepository`].
- The answer is the deleted `Repository` [M]. The repository's policies and tags go with it: each is addressed only through the repository [M][N].

## 4. Tags

- `TagResource` adds tags: "Existing tags on a resource are not changed if they are not specified in the request parameters" [M]. A key sent again, in a later call or twice in one, is inferred to take the last value sent [N]. **UNVERIFIED** (ECR-05).
- `UntagResource` is documented only as "Deletes specified tags from a resource" [M], with no word on a key the repository does not carry. It is inferred to be ignored, since none of the errors the operation declares is documented for a missing tag [M][N]. **UNVERIFIED** (ECR-05).
- `Key` and `Value` are both required members [M `Tag`]. A key is at most 128 characters and a value at most 256, stated in prose, not as a constraint; the error is `InvalidTagParameterException`, whose documentation repeats the limits [M].
- No minimum length is stated for a key, in prose or as a constraint [M `TagKey`]. An empty key is inferred to be refused with `InvalidTagParameterException` too, the one tag error that is not about the number of tags [N]. **UNVERIFIED** (ECR-05).
- At most 50 tags on a repository: `TooManyTagsException` [M].
- "Currently, the only supported resource is an Amazon ECR repository" [M `TagResourceRequest$resourceArn`]. The answer to an ARN of anything else, or of a repository in another region than the call's, is inferred to be `InvalidParameterException` [N]. An ARN that carries another account is inferred to name the repository in that account's registry, as `registryId` does for the other operations [N]. **UNVERIFIED** (ECR-05).
- Whether a key beginning `aws:` is refused, the texts of both tag errors and the order `ListTagsForResource` answers in are **UNVERIFIED** (ECR-05).

## 5. Scanning and tag mutability

- `PutImageScanningConfiguration` replaces the repository's `scanOnPush` and echoes it with the registry id and name [M]. The API is "being deprecated, in favor of specifying the image scanning configuration at the registry level" [M].
- `PutImageTagMutability` replaces the setting and its exclusion filters and echoes both [M]. The values are `MUTABLE`, `IMMUTABLE`, `IMMUTABLE_WITH_EXCLUSION` and `MUTABLE_WITH_EXCLUSION`; there are 1 to 5 filters, each of type `WILDCARD` with 1 to 128 characters of `[0-9a-zA-Z._*-]` [M].
- What AWS answers to filters sent with a value that takes none, or to an `_WITH_EXCLUSION` value sent without filters, is not documented [M]. **UNVERIFIED** (ECR-06).
- Both settings act only when an image is pushed [M `CreateRepositoryRequest`], so they have no effect in a repository that never receives one.

## 6. Repository policy

- `SetRepositoryPolicy` takes `policyText`, 0 to 10240 characters, and `force` [M]. The text is an IAM policy document without `Resource`; the example uses `Version` `2008-10-17` [M `GetRepositoryPolicy`].
- A refused document answers `InvalidParameterException` with a message that contains `Invalid repository policy provided`: the provider's binary carries that string [T], as the text the provider waits on when a principal it just created has not propagated [K]. The rest of the message is the last form of section 2.3 with parameter `PolicyText` [K]. **UNVERIFIED** (ECR-07).
- `force` is needed for a policy that "would prevent you from setting another policy in the future" [M `SetRepositoryPolicyRequest$force`]. The error without it is not documented. **UNVERIFIED** (ECR-07).
- What `GetRepositoryPolicy` returns may not be the text that was sent: the model's example output is laid out as `"Version" : "2008-10-17"` with spaces before the colons [M], which suggests AWS stores a parsed document and prints it [N]. **UNVERIFIED** (ECR-07). A client that compares documents rather than texts, as Terraform does, sees no difference.
- `DeleteRepositoryPolicy` answers the policy it deleted [M].

## 7. Lifecycle policy

- `PutLifecyclePolicy` takes `lifecyclePolicyText`, 100 to 30720 characters [M `LifecyclePolicyText`], and echoes it. The model does not describe the text's grammar. It is recalled to be a JSON object whose `rules` is a list [K]. **UNVERIFIED** (ECR-08).
- A text that is not such a policy is inferred to answer `InvalidParameterException` with the last form of section 2.3 and parameter `LifecyclePolicyText` [K]. Which rules AWS refuses, and with which texts, is **UNVERIFIED** (ECR-08).
- `GetLifecyclePolicy` and `DeleteLifecyclePolicy` answer the text and `lastEvaluatedAt`, "the time stamp of the last time that the lifecycle policy was run" [M]. For a policy that never ran, whether the member is absent or an epoch is **UNVERIFIED** (ECR-08).
- Rules expire images [M `LifecyclePolicyPreviewResult`], so a policy has no effect in a repository that holds none.

## 8. DescribeImages on an empty repository

- A missing repository is `RepositoryNotFoundException`; an image named in `imageIds` that the repository does not hold is `ImageNotFoundException`, "The image requested does not exist in the specified repository" [M].
- With no `imageIds`, the answer for a repository that holds no image is an empty `imageDetails` list [N]: the operation lists "metadata about the images in a repository", and no error it declares fits an empty one [M]. The provider accepts an empty list [I]. Whether AWS sends `[]` or leaves the member out is **UNVERIFIED** (ECR-09).

## 9. IAM

- Each operation in scope authorizes the action of its own name; `CreateRepository` also authorizes `ecr:TagResource` [A], which is inferred to apply only when the call carries tags, as for the other services' creates ([iam-enforcement-surfaces.md 10.2](iam-enforcement-surfaces.md)) [N]. **UNVERIFIED** (ECR-10).
- The resource is the repository ARN [P]. `DescribeRepositories` without names lists the registry, so it names no repository; its denial is inferred to name `repository/*`, as the recorded denials of the listings of other services name their resource type ([iam-enforcement-surfaces.md 12.3](iam-enforcement-surfaces.md)) [N]. Whether a policy that allows the action on repository ARNs alone allows a listing is **UNVERIFIED**, as is the denial (ECR-10).
- The model declares no access-denied shape [M], so the denial is inferred to be the generic `com.amazon.coral.service#AccessDeniedException` with status 400 and body key `Message`, as recorded for the other awsJson services without a shape of their own ([iam-enforcement-surfaces.md 12.3](iam-enforcement-surfaces.md)) [N]. **UNVERIFIED** (ECR-10).
- The throttling error is likewise the generic `ThrottlingException`: the model declares none [M][N].
- A repository policy grants or denies a principal beside its identity policies ("resource-based permissions using IAM") [M, service documentation]. understudy does not evaluate it (section 11).

## 10. Terraform

`hashicorp/aws` v6.75.0 with Terraform 1.17.3.

- `data "aws_ecr_repository"` calls `DescribeRepositories`, then always `DescribeImages`, whose failure fails the read [I].
- `BatchGetImage` is not called by the repository, repository policy and lifecycle policy resources or by the data source [I].

What v6.68.0, the version the conformance suite pins, sent while `conformance/terraform/ecr.tf`'s ECR resources were applied, planned, updated and destroyed, read from understudy's journal on 2026-12-30 [T]:

- `aws_ecr_repository` creates with `CreateRepository`, tags included, and reads with `DescribeRepositories` by name, then `ListTagsForResource`. An update calls `TagResource`, `PutImageTagMutability` and `PutImageScanningConfiguration`, the last two with the `registryId` it read back. A destroy calls `DeleteRepository` with `registryId` and `force_delete` as `force`, then `DescribeRepositories` until it answers `RepositoryNotFoundException`.
- `aws_ecr_repository_policy` uses `SetRepositoryPolicy`, `GetRepositoryPolicy` and `DeleteRepositoryPolicy`.
- `aws_ecr_lifecycle_policy` uses `PutLifecyclePolicy`, `GetLifecyclePolicy` and `DeleteLifecyclePolicy`, and replaces the policy on a change: delete, then put.
- `data "aws_ecr_repository"` calls `DescribeRepositories`, `DescribeImages` with neither `imageIds` nor a filter, and `ListTagsForResource`, as section 8 needs.

## 11. What understudy does

### 11.1 Depth

A control plane with no registry. A repository is a name with settings; nothing can be pushed to it or pulled from it, and it never holds an image. The images Lambda runs are in the local Docker image store, and ECR neither lists nor checks them.

| Operations | Mark | Why |
|---|---|---|
| `CreateRepository` | partial | the encryption configuration is stored and echoed; no key is looked up and nothing is encrypted |
| `DeleteRepository` | full | section 3.4 settles it for a repository with no images |
| `DescribeRepositories`, the tag operations | partial | sections 3.3 and 4 leave answers open, which the coverage notes name |
| `PutImageScanningConfiguration`, `PutImageTagMutability` | stored-only | they act on a push |
| the repository policy operations | stored-only | the policy is never evaluated, under any `iam.enforce` mode |
| the lifecycle policy operations | stored-only | there is no image to expire |
| `DescribeImages` | partial | always an empty list, also for a call that names images |

- `DescribeImages` answers an empty list even when `imageIds` names images, where AWS answers `ImageNotFoundException` (section 8). This is the depth agreed in [issue 48](https://github.com/sustinbebustin/understudy/issues/48), and the coverage note says so.
- `DeleteRepository` succeeds with or without `force`, since a repository is always empty.
- A function's `ImageUri` need not name a repository that exists.
- `registryId` names the account whose repositories a call addresses, in the call's region.
- Everything else, `BatchGetImage` and `GetAuthorizationToken` included, answers 501.

### 11.2 Choices the sources leave open

| Switch | Value | Case |
|---|---|---|
| `ecr.error.message-text` | the texts of section 2.3 | ECR-01 |
| `ecr.describe-repositories.order` | by name | ECR-04 |
| `ecr.policy-text.echo` | the text as it was sent, for both policies | ECR-07, ECR-08 |
| `ecr.denial.status` | generic `AccessDeniedException`, 400, body key `Message` | ECR-10 |

## 12. Recording queue

For a maintainer with the [recording kit](../recording-kit.md). Each case records the raw exchange.

- **ECR-01.** `DescribeRepositories`, `GetRepositoryPolicy` and `GetLifecyclePolicy` of a missing repository; the last two of a repository with no policy; `CreateRepository` twice.
- **ECR-02.** `CreateRepository` with the names `A`, `a`, `Upper`, `1a`, `a__b`, `a--b`, `a//b` and one of 257 characters; with `imageTagMutability` `NOPE`; `PutLifecyclePolicy` with a 99-character text.
- **ECR-03.** `CreateRepository` with only a name; with encryption type `KMS` and no key; with a key by alias, by id and by ARN; with a key that does not exist.
- **ECR-04.** `DescribeRepositories` with one existing and one missing name; with names and `maxResults`; with a made-up `nextToken`; over at least three repositories created out of name order, with `maxResults` 2.
- **ECR-05.** `TagResource` with 51 tags, a 129-character key, a 257-character value, an empty key and a key beginning `aws:`; with a key the repository carries, and with one key twice; with the ARN of a queue, of a missing repository, of a repository in another region and of one in another account; `UntagResource` with a key the repository does not carry; `ListTagsForResource` after tags set out of order.
- **ECR-06.** `PutImageTagMutability` with `MUTABLE` and a filter; with `IMMUTABLE_WITH_EXCLUSION` and none.
- **ECR-07.** `SetRepositoryPolicy` with text that is not JSON, with a missing principal, with a policy that locks the caller out with and without `force`, and with compact JSON, then `GetRepositoryPolicy`.
- **ECR-08.** `PutLifecyclePolicy` with text that is not JSON, with no `rules`, with a rule that lacks `action`, and with a valid policy, then `GetLifecyclePolicy` at once.
- **ECR-09.** `DescribeImages` of an empty repository with no `imageIds`, and with one tag.
- **ECR-10.** `DescribeRepositories` with and without names, and `CreateRepository` with tags, as a role session with no permissions; `CreateRepository` with and without tags, as one allowed `ecr:CreateRepository` alone.
