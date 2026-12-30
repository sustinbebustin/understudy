// Package ecr implements the control plane of Amazon ECR's private registry
// (ecr.md): repositories with their settings, tags, repository policy and
// lifecycle policy. There is no registry behind it. Nothing can be pushed or
// pulled, so a repository never holds an image, and every operation that
// moves or reads one stays unbound and answers 501, except DescribeImages,
// which answers the empty list Terraform's data source needs.
//
// The images Lambda runs are in the local Docker image store, under the name
// a repository's URI gives them. This package neither reads that store nor
// checks a function's image against its repositories, so it works with no
// Docker present.
//
// A repository policy is stored and never evaluated. The service implements
// neither authz.PolicyProvider nor authz.StoredPolicyReader, so no
// iam.enforce mode sees one.
package ecr
