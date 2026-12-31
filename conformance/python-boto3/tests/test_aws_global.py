"""IAM and STS clients built with the pseudo-region aws-global.

AWS's Java v2 samples build their IAM clients with Region.AWS_GLOBAL, and boto3 takes
region_name="aws-global" the same way. On AWS such a client signs us-east-1, by the
services' endpoint rules; against an endpoint override it signs its region as given, a
scope region that is no region (sigv4-checksums-endpoints.md 1.4).

understudy serves that scope for IAM and STS as a leniency of its own. What AWS answers
a request really scoped to aws-global is not recorded for either service (recording
queue AUTH-09), so these tests say that the client construction works here as it does
on AWS, and nothing about AWS's answer to the scope. S3 refuses the scope as recorded
(s3.md 3.2), which boto3 never sends: its S3 client keeps us-east-1.
"""

from __future__ import annotations

import json
import re
from collections.abc import Callable
from typing import Any

from support import http_get, uniq

TRUST_ROOT = json.dumps(
    {
        "Version": "2012-10-17",
        "Statement": [
            {
                "Effect": "Allow",
                "Principal": {"AWS": "arn:aws:iam::000000000000:root"},
                "Action": "sts:AssumeRole",
            }
        ],
    }
)


def _record_scopes(client: Any, service: str) -> list[str]:
    """The credential scope of every request the client sends from here on."""
    scopes: list[str] = []

    def record(request: Any, **_: Any) -> None:
        sent = request.headers.get("Authorization", "")
        # botocore hands prepared header values over as bytes or text.
        text = sent.decode() if isinstance(sent, bytes) else sent
        found = re.search(r"Credential=[^/]+/([^,]+)", text)
        if found is not None:
            scopes.append(found.group(1))

    client.meta.events.register(f"before-send.{service}", record)
    return scopes


def test_an_iam_client_built_with_aws_global_is_served(make_client: Callable[..., Any], iam: Any, cleanup: Any) -> None:
    client = make_client("iam", region="aws-global")
    scopes = _record_scopes(client, "iam")
    name = uniq("conf-global-role")

    created = client.create_role(RoleName=name, AssumeRolePolicyDocument=TRUST_ROOT)["Role"]
    cleanup.add(iam.delete_role, RoleName=name)

    # The test is about the scope a client sends under an endpoint override; without it
    # the calls prove nothing about aws-global.
    assert scopes, "the client sent no signed request"
    assert all(re.fullmatch(r"\d{8}/aws-global/iam/aws4_request", scope) for scope in scopes), scopes
    # IAM is global: the role is the account's, whichever region a client signs for.
    assert created["Arn"] == f"arn:aws:iam::000000000000:role/{name}"
    assert iam.get_role(RoleName=name)["Role"]["RoleId"] == created["RoleId"]
    assert name in [role["RoleName"] for page in client.get_paginator("list_roles").paginate() for role in page["Roles"]]


def test_an_sts_client_built_with_aws_global_is_served(make_client: Callable[..., Any]) -> None:
    client = make_client("sts", region="aws-global")
    scopes = _record_scopes(client, "sts")

    ident = client.get_caller_identity()

    assert scopes and all(re.fullmatch(r"\d{8}/aws-global/sts/aws4_request", scope) for scope in scopes), scopes
    assert ident["Account"] == "000000000000"
    assert ident["Arn"] == "arn:aws:iam::000000000000:root"


def test_a_presigned_sts_url_scoped_to_aws_global_is_served(make_client: Callable[..., Any]) -> None:
    # The form of an EKS token: a presigned GetCallerIdentity URL, fetched with no SDK.
    client = make_client("sts", region="aws-global")
    url = client.generate_presigned_url("get_caller_identity", ExpiresIn=60, HttpMethod="GET")
    assert "%2Faws-global%2Fsts%2Faws4_request" in url, url

    status, _, body = http_get(url)

    assert status == 200, body
    assert b"<Account>000000000000</Account>" in body
