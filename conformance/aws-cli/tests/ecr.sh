#!/usr/bin/env bash
# ECR: the control plane of a repository, and the calls that need the
# registry understudy does not have.
# Arbiter: docs/research/ecr.md. Message texts are not recorded, so the tests
# read error codes only.

ECR_PULL_POLICY='{"Version":"2012-10-17","Statement":[{"Sid":"LambdaPull","Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":["ecr:BatchGetImage","ecr:GetDownloadUrlForLayer"]}]}'
ECR_LIFECYCLE_POLICY='{"rules":[{"rulePriority":1,"selection":{"tagStatus":"any","countType":"imageCountMoreThan","countNumber":10},"action":{"type":"expire"}}]}'

# The ARN and URI forms (ecr.md 2.2), the defaults (3.2), one repository per
# name, the settings read back (5), tags by ARN (4), and the delete (3.4).
test_ecr_repository_lifecycle() {
  local name arn
  name="$(new_name ecr)/app"
  aws_ok ecr create-repository --repository-name "$name" --tags Key=team,Value=orders
  assert_jq_match '.repository.repositoryArn' "^arn:aws:ecr:${AWS_REGION}:[0-9]{12}:repository/${name}\$"
  assert_jq_match '.repository.repositoryUri' "^[0-9]{12}\\.dkr\\.ecr\\.${AWS_REGION}\\.amazonaws\\.com/${name}\$"
  assert_jq '.repository.imageTagMutability' MUTABLE
  assert_jq '.repository.imageScanningConfiguration.scanOnPush' false
  assert_jq '.repository.encryptionConfiguration.encryptionType' AES256
  arn=$(jqv '.repository.repositoryArn')
  aws_error RepositoryAlreadyExistsException 400 ecr create-repository --repository-name "$name"

  aws_ok ecr put-image-scanning-configuration --repository-name "$name" --image-scanning-configuration scanOnPush=true
  aws_ok ecr put-image-tag-mutability --repository-name "$name" --image-tag-mutability IMMUTABLE
  aws_ok ecr describe-repositories --repository-names "$name"
  assert_jq '.repositories | length' 1
  assert_jq '.repositories[0].imageScanningConfiguration.scanOnPush' true
  assert_jq '.repositories[0].imageTagMutability' IMMUTABLE

  aws_ok ecr tag-resource --resource-arn "$arn" --tags Key=stage,Value=dev
  aws_ok ecr untag-resource --resource-arn "$arn" --tag-keys team
  aws_ok ecr list-tags-for-resource --resource-arn "$arn"
  assert_jq '.tags | length' 1
  assert_jq '.tags[0].Key' stage

  aws_ok ecr delete-repository --repository-name "$name"
  assert_jq '.repository.repositoryArn' "$arn"
  aws_error RepositoryNotFoundException 400 ecr describe-repositories --repository-names "$name"
}

# Each policy is absent, set, read back and deleted, with its own not-found
# error (ecr.md 6, 7).
test_ecr_policies() {
  local name
  name=$(new_name ecr-policy)
  aws_ok ecr create-repository --repository-name "$name"

  aws_error RepositoryPolicyNotFoundException 400 ecr get-repository-policy --repository-name "$name"
  aws_ok ecr set-repository-policy --repository-name "$name" --policy-text "$ECR_PULL_POLICY"
  aws_ok ecr get-repository-policy --repository-name "$name"
  assert_jq '.policyText | fromjson | .Statement[0].Sid' LambdaPull
  aws_ok ecr delete-repository-policy --repository-name "$name"
  aws_error RepositoryPolicyNotFoundException 400 ecr get-repository-policy --repository-name "$name"

  aws_error LifecyclePolicyNotFoundException 400 ecr get-lifecycle-policy --repository-name "$name"
  aws_ok ecr put-lifecycle-policy --repository-name "$name" --lifecycle-policy-text "$ECR_LIFECYCLE_POLICY"
  aws_ok ecr get-lifecycle-policy --repository-name "$name"
  assert_jq '.lifecyclePolicyText | fromjson | .rules[0].selection.countNumber' 10
  aws_ok ecr delete-lifecycle-policy --repository-name "$name"
  aws_error LifecyclePolicyNotFoundException 400 ecr get-lifecycle-policy --repository-name "$name"

  aws_ok ecr delete-repository --repository-name "$name" --force
}

# An empty repository lists no image and a missing one is an error (ecr.md
# 8); what a pull or a login asks for answers 501, since there is no registry
# (ecr.md 11.1).
test_ecr_has_no_images() {
  local name
  name=$(new_name ecr-images)
  aws_ok ecr create-repository --repository-name "$name"
  aws_ok ecr describe-images --repository-name "$name"
  assert_jq_true '.imageDetails == []'
  aws_error RepositoryNotFoundException 400 ecr describe-images --repository-name "$(new_name ecr-absent)"
  aws_error NotImplemented 501 ecr batch-get-image --repository-name "$name" --image-ids imageTag=latest
  aws_error NotImplemented 501 ecr get-login-password
  aws_ok ecr delete-repository --repository-name "$name"
}
