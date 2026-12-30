# ECR: a repository with a repository policy and a lifecycle policy, read back
# through the data source, and a container-image function whose image_uri is
# built from repository_url. understudy has no registry, so nothing is
# pushed: run.sh tags the image under that URI in the local Docker image
# store before the apply, and check_ecr invokes the function
# (docs/research/ecr.md 10, 11.1). The update step changes the tag
# mutability, the scan setting, the tags, both policies and the function's
# memory. A second repository keeps every default.

resource "aws_ecr_repository" "app" {
  name                 = "${var.name_prefix}-${var.run_id}/worker"
  image_tag_mutability = local.updated ? "IMMUTABLE" : "MUTABLE"
  force_delete         = true

  image_scanning_configuration {
    scan_on_push = !local.updated
  }

  tags = merge(
    { Purpose = "worker-images" },
    local.updated ? { Stage = "updated" } : {},
  )
}

resource "aws_ecr_repository" "defaults" {
  name = "${var.name_prefix}-${var.run_id}/defaults"
}

# What Lambda needs to pull the image on AWS. understudy stores the policy
# and never evaluates it.
data "aws_iam_policy_document" "ecr_pull" {
  statement {
    sid    = "LambdaECRImageRetrievalPolicy"
    effect = "Allow"
    actions = concat(
      ["ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"],
      local.updated ? ["ecr:DescribeImages"] : [],
    )

    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

resource "aws_ecr_repository_policy" "app" {
  repository = aws_ecr_repository.app.name
  policy     = data.aws_iam_policy_document.ecr_pull.json
}

resource "aws_ecr_lifecycle_policy" "app" {
  repository = aws_ecr_repository.app.name

  policy = jsonencode({
    rules = [{
      rulePriority = 1
      description  = "Keep the last images"
      selection = {
        tagStatus   = "any"
        countType   = "imageCountMoreThan"
        countNumber = local.updated ? 20 : 10
      }
      action = { type = "expire" }
    }]
  })
}

data "aws_ecr_repository" "app" {
  name = aws_ecr_repository.app.name
}

# Fixtures: the function that runs the repository's image, its role and its
# log group.
resource "aws_iam_role" "ecr_function" {
  name = "${var.name_prefix}-function"

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy_attachment" "ecr_function_logs" {
  role       = aws_iam_role.ecr_function.name
  policy_arn = "arn:${local.partition}:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
}

resource "aws_cloudwatch_log_group" "ecr_function" {
  name = "/aws/lambda/${var.name_prefix}-worker"
}

resource "aws_lambda_function" "ecr" {
  function_name = "${var.name_prefix}-worker"
  role          = aws_iam_role.ecr_function.arn
  package_type  = "Image"
  image_uri     = "${aws_ecr_repository.app.repository_url}:latest"
  architectures = ["x86_64"]
  memory_size   = local.updated ? 256 : 128

  depends_on = [
    aws_cloudwatch_log_group.ecr_function,
    aws_iam_role_policy_attachment.ecr_function_logs,
  ]
}

output "ecr_repository_url" {
  value = data.aws_ecr_repository.app.repository_url
}

output "ecr_function_name" {
  value = aws_lambda_function.ecr.function_name
}
