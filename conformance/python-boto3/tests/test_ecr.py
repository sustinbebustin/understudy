"""ECR (docs/research/ecr.md): the control plane of a repository, and the calls that need the
registry understudy does not have. Message texts are not recorded, so the tests read error
codes only."""

from __future__ import annotations

import json
from collections.abc import Callable
from typing import Any

import pytest

from support import raises, status_of, uniq

PULL_POLICY = {
    "Version": "2012-10-17",
    "Statement": [
        {
            "Sid": "LambdaPull",
            "Effect": "Allow",
            "Principal": {"Service": "lambda.amazonaws.com"},
            "Action": ["ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"],
        }
    ],
}
LIFECYCLE_POLICY = {
    "rules": [
        {
            "rulePriority": 1,
            "selection": {"tagStatus": "any", "countType": "imageCountMoreThan", "countNumber": 10},
            "action": {"type": "expire"},
        }
    ]
}


@pytest.fixture(scope="module")
def ecr(make_client: Callable[..., Any]) -> Any:
    return make_client("ecr")


@pytest.fixture
def repository(ecr: Any, cleanup: Any) -> dict[str, Any]:
    name = uniq("ecr") + "/app"
    created = ecr.create_repository(repositoryName=name, tags=[{"Key": "team", "Value": "orders"}])["repository"]
    cleanup.add(ecr.delete_repository, repositoryName=name, force=True)
    return created


def test_repository_lifecycle(ecr: Any, repository: dict[str, Any]) -> None:
    """The ARN and URI forms (ecr.md 2.2), the defaults (3.2), one repository per name, the
    settings read back (5), tags by ARN (4), and the delete (3.4)."""
    name, arn, registry = repository["repositoryName"], repository["repositoryArn"], repository["registryId"]
    region = ecr.meta.region_name
    assert arn == f"arn:aws:ecr:{region}:{registry}:repository/{name}"
    assert repository["repositoryUri"] == f"{registry}.dkr.ecr.{region}.amazonaws.com/{name}"
    assert repository["imageTagMutability"] == "MUTABLE"
    assert repository["imageScanningConfiguration"] == {"scanOnPush": False}
    assert repository["encryptionConfiguration"] == {"encryptionType": "AES256"}

    with raises("RepositoryAlreadyExistsException"):
        ecr.create_repository(repositoryName=name)

    ecr.put_image_scanning_configuration(repositoryName=name, imageScanningConfiguration={"scanOnPush": True})
    ecr.put_image_tag_mutability(repositoryName=name, imageTagMutability="IMMUTABLE")
    pages = ecr.get_paginator("describe_repositories").paginate(PaginationConfig={"PageSize": 1})
    (got,) = [r for page in pages for r in page["repositories"] if r["repositoryName"] == name]
    assert got["imageScanningConfiguration"] == {"scanOnPush": True}
    assert got["imageTagMutability"] == "IMMUTABLE"
    assert got["createdAt"] == repository["createdAt"]

    ecr.tag_resource(resourceArn=arn, tags=[{"Key": "stage", "Value": "dev"}])
    ecr.untag_resource(resourceArn=arn, tagKeys=["team"])
    assert ecr.list_tags_for_resource(resourceArn=arn)["tags"] == [{"Key": "stage", "Value": "dev"}]

    assert ecr.delete_repository(repositoryName=name)["repository"]["repositoryArn"] == arn
    with raises("RepositoryNotFoundException"):
        ecr.describe_repositories(repositoryNames=[name])


def test_policies(ecr: Any, repository: dict[str, Any]) -> None:
    """Each policy is absent, set, read back and deleted, with its own not-found error
    (ecr.md 6, 7)."""
    name = repository["repositoryName"]
    with raises("RepositoryPolicyNotFoundException"):
        ecr.get_repository_policy(repositoryName=name)
    ecr.set_repository_policy(repositoryName=name, policyText=json.dumps(PULL_POLICY))
    assert json.loads(ecr.get_repository_policy(repositoryName=name)["policyText"]) == PULL_POLICY
    ecr.delete_repository_policy(repositoryName=name)
    with raises("RepositoryPolicyNotFoundException"):
        ecr.get_repository_policy(repositoryName=name)

    with raises("LifecyclePolicyNotFoundException"):
        ecr.get_lifecycle_policy(repositoryName=name)
    ecr.put_lifecycle_policy(repositoryName=name, lifecyclePolicyText=json.dumps(LIFECYCLE_POLICY))
    assert json.loads(ecr.get_lifecycle_policy(repositoryName=name)["lifecyclePolicyText"]) == LIFECYCLE_POLICY
    ecr.delete_lifecycle_policy(repositoryName=name)
    with raises("LifecyclePolicyNotFoundException"):
        ecr.get_lifecycle_policy(repositoryName=name)


def test_describe_images_is_empty(ecr: Any, repository: dict[str, Any]) -> None:
    """An empty repository lists no image; a missing one is an error (ecr.md 8)."""
    assert ecr.describe_images(repositoryName=repository["repositoryName"])["imageDetails"] == []
    with raises("RepositoryNotFoundException"):
        ecr.describe_images(repositoryName=uniq("ecr-absent"))


def test_no_registry(ecr: Any, repository: dict[str, Any]) -> None:
    """What a pull or a login asks for answers 501, since there is no registry (ecr.md 11.1)."""
    with raises("NotImplemented") as pull:
        ecr.batch_get_image(repositoryName=repository["repositoryName"], imageIds=[{"imageTag": "latest"}])
    assert status_of(pull.value) == 501
    with raises("NotImplemented") as login:
        ecr.get_authorization_token()
    assert status_of(login.value) == 501
