package gosdk_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecr/types"
)

// Research: docs/research/ecr.md. Message texts are not recorded, so the
// tests read error types only.

const (
	ecrPullPolicy = `{"Version":"2012-10-17","Statement":[{"Sid":"LambdaPull","Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":["ecr:BatchGetImage","ecr:GetDownloadUrlForLayer"]}]}`
	ecrLifecycle  = `{"rules":[{"rulePriority":1,"selection":{"tagStatus":"any","countType":"imageCountMoreThan","countNumber":10},"action":{"type":"expire"}}]}`
)

// createRepository creates a repository, deleted at the end of the test.
func createRepository(t *testing.T, client *ecr.Client, in *ecr.CreateRepositoryInput) *types.Repository {
	t.Helper()
	out, err := client.CreateRepository(t.Context(), in)
	ok(t, err, "CreateRepository")
	t.Cleanup(func() {
		_, _ = client.DeleteRepository(context.Background(), &ecr.DeleteRepositoryInput{RepositoryName: in.RepositoryName, Force: true})
	})
	return out.Repository
}

// A repository carries AWS's ARN and URI forms and defaults, reads its
// settings and tags back, exists once, and is gone after its delete
// (ecr.md 2.2, 3.2, 3.4, 4, 5).
func TestECRRepositoryLifecycle(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := ecr.NewFromConfig(awsCfg)
	repository := name(t, "ecr") + "/app"

	repo := createRepository(t, client, &ecr.CreateRepositoryInput{
		RepositoryName: aws.String(repository),
		Tags:           []types.Tag{{Key: aws.String("team"), Value: aws.String("orders")}},
	})
	if want := "arn:aws:ecr:" + region() + ":" + account(t) + ":repository/" + repository; aws.ToString(repo.RepositoryArn) != want {
		t.Errorf("RepositoryArn = %s, want %s", aws.ToString(repo.RepositoryArn), want)
	}
	if want := account(t) + ".dkr.ecr." + region() + ".amazonaws.com/" + repository; aws.ToString(repo.RepositoryUri) != want {
		t.Errorf("RepositoryUri = %s, want %s", aws.ToString(repo.RepositoryUri), want)
	}
	if repo.ImageTagMutability != types.ImageTagMutabilityMutable || repo.CreatedAt == nil ||
		repo.EncryptionConfiguration == nil || repo.EncryptionConfiguration.EncryptionType != types.EncryptionTypeAes256 {
		t.Errorf("CreateRepository = %+v, want MUTABLE, AES256 and a creation time", repo)
	}

	_, err := client.CreateRepository(ctx, &ecr.CreateRepositoryInput{RepositoryName: aws.String(repository)})
	errAs[*types.RepositoryAlreadyExistsException](t, err, "CreateRepository twice")

	_, err = client.PutImageScanningConfiguration(ctx, &ecr.PutImageScanningConfigurationInput{
		RepositoryName: aws.String(repository), ImageScanningConfiguration: &types.ImageScanningConfiguration{ScanOnPush: true},
	})
	ok(t, err, "PutImageScanningConfiguration")
	_, err = client.PutImageTagMutability(ctx, &ecr.PutImageTagMutabilityInput{
		RepositoryName: aws.String(repository), ImageTagMutability: types.ImageTagMutabilityImmutable,
	})
	ok(t, err, "PutImageTagMutability")
	described, err := client.DescribeRepositories(ctx, &ecr.DescribeRepositoriesInput{RepositoryNames: []string{repository}})
	ok(t, err, "DescribeRepositories")
	if len(described.Repositories) != 1 || described.Repositories[0].ImageTagMutability != types.ImageTagMutabilityImmutable ||
		described.Repositories[0].ImageScanningConfiguration == nil || !described.Repositories[0].ImageScanningConfiguration.ScanOnPush {
		t.Errorf("DescribeRepositories = %+v, want one IMMUTABLE repository scanned on push", described.Repositories)
	}

	_, err = client.TagResource(ctx, &ecr.TagResourceInput{ResourceArn: repo.RepositoryArn, Tags: []types.Tag{{Key: aws.String("stage"), Value: aws.String("dev")}}})
	ok(t, err, "TagResource")
	_, err = client.UntagResource(ctx, &ecr.UntagResourceInput{ResourceArn: repo.RepositoryArn, TagKeys: []string{"team"}})
	ok(t, err, "UntagResource")
	tags, err := client.ListTagsForResource(ctx, &ecr.ListTagsForResourceInput{ResourceArn: repo.RepositoryArn})
	ok(t, err, "ListTagsForResource")
	if len(tags.Tags) != 1 || aws.ToString(tags.Tags[0].Key) != "stage" || aws.ToString(tags.Tags[0].Value) != "dev" {
		t.Errorf("ListTagsForResource = %+v, want stage=dev alone", tags.Tags)
	}

	deleted, err := client.DeleteRepository(ctx, &ecr.DeleteRepositoryInput{RepositoryName: aws.String(repository)})
	ok(t, err, "DeleteRepository")
	if aws.ToString(deleted.Repository.RepositoryName) != repository {
		t.Errorf("DeleteRepository answered %+v, want %s", deleted.Repository, repository)
	}
	_, err = client.DescribeRepositories(ctx, &ecr.DescribeRepositoriesInput{RepositoryNames: []string{repository}})
	errAs[*types.RepositoryNotFoundException](t, err, "DescribeRepositories after the delete")
}

// Each policy is absent, set, read back and deleted, with its own not-found
// error (ecr.md 6, 7).
func TestECRPolicies(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := ecr.NewFromConfig(awsCfg)
	repository := aws.String(name(t, "ecr-policy"))
	createRepository(t, client, &ecr.CreateRepositoryInput{RepositoryName: repository})

	_, err := client.GetRepositoryPolicy(ctx, &ecr.GetRepositoryPolicyInput{RepositoryName: repository})
	errAs[*types.RepositoryPolicyNotFoundException](t, err, "GetRepositoryPolicy before the set")
	_, err = client.SetRepositoryPolicy(ctx, &ecr.SetRepositoryPolicyInput{RepositoryName: repository, PolicyText: aws.String(ecrPullPolicy)})
	ok(t, err, "SetRepositoryPolicy")
	policy, err := client.GetRepositoryPolicy(ctx, &ecr.GetRepositoryPolicyInput{RepositoryName: repository})
	ok(t, err, "GetRepositoryPolicy")
	wantJSONEqual(t, "repository policy", aws.ToString(policy.PolicyText), ecrPullPolicy)
	_, err = client.DeleteRepositoryPolicy(ctx, &ecr.DeleteRepositoryPolicyInput{RepositoryName: repository})
	ok(t, err, "DeleteRepositoryPolicy")
	_, err = client.GetRepositoryPolicy(ctx, &ecr.GetRepositoryPolicyInput{RepositoryName: repository})
	errAs[*types.RepositoryPolicyNotFoundException](t, err, "GetRepositoryPolicy after the delete")

	_, err = client.GetLifecyclePolicy(ctx, &ecr.GetLifecyclePolicyInput{RepositoryName: repository})
	errAs[*types.LifecyclePolicyNotFoundException](t, err, "GetLifecyclePolicy before the put")
	_, err = client.PutLifecyclePolicy(ctx, &ecr.PutLifecyclePolicyInput{RepositoryName: repository, LifecyclePolicyText: aws.String(ecrLifecycle)})
	ok(t, err, "PutLifecyclePolicy")
	lifecycle, err := client.GetLifecyclePolicy(ctx, &ecr.GetLifecyclePolicyInput{RepositoryName: repository})
	ok(t, err, "GetLifecyclePolicy")
	wantJSONEqual(t, "lifecycle policy", aws.ToString(lifecycle.LifecyclePolicyText), ecrLifecycle)
	_, err = client.DeleteLifecyclePolicy(ctx, &ecr.DeleteLifecyclePolicyInput{RepositoryName: repository})
	ok(t, err, "DeleteLifecyclePolicy")
	_, err = client.GetLifecyclePolicy(ctx, &ecr.GetLifecyclePolicyInput{RepositoryName: repository})
	errAs[*types.LifecyclePolicyNotFoundException](t, err, "GetLifecyclePolicy after the delete")
}

// An empty repository lists no image, a missing one is an error (ecr.md 8),
// and what a pull or a login asks for answers 501, since there is no
// registry (ecr.md 11.1).
func TestECRHasNoImages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := ecr.NewFromConfig(awsCfg)
	repository := aws.String(name(t, "ecr-images"))
	createRepository(t, client, &ecr.CreateRepositoryInput{RepositoryName: repository})

	images, err := client.DescribeImages(ctx, &ecr.DescribeImagesInput{RepositoryName: repository})
	ok(t, err, "DescribeImages")
	if images.ImageDetails == nil || len(images.ImageDetails) != 0 {
		t.Errorf("ImageDetails = %#v, want an empty list", images.ImageDetails)
	}
	_, err = client.DescribeImages(ctx, &ecr.DescribeImagesInput{RepositoryName: aws.String(name(t, "ecr-absent"))})
	errAs[*types.RepositoryNotFoundException](t, err, "DescribeImages of a missing repository")

	_, err = client.BatchGetImage(ctx, &ecr.BatchGetImageInput{RepositoryName: repository, ImageIds: []types.ImageIdentifier{{ImageTag: aws.String("latest")}}})
	apiErr(t, err, "BatchGetImage", "NotImplemented")
	wantStatus(t, err, "BatchGetImage", http.StatusNotImplemented)
	_, err = client.GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	apiErr(t, err, "GetAuthorizationToken", "NotImplemented")
	wantStatus(t, err, "GetAuthorizationToken", http.StatusNotImplemented)
}
