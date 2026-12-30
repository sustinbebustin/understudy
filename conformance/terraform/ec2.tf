# EC2: the lookups and security groups in front of a VPC-attached Lambda
# function (ec2.md 2). The VPCs are not Terraform's: the default one exists in
# every account and Region, and run.sh declares the prod one under ec2.vpcs.
# The postconditions hold what the lookups must find. The update step changes
# inline rules, tags, and the ports, peers and descriptions of the rule
# resources, which the provider modifies in place (ModifySecurityGroupRules).

data "aws_vpc" "default" {
  default = true

  lifecycle {
    postcondition {
      condition     = self.cidr_block == "172.31.0.0/16" && self.enable_dns_support && self.enable_dns_hostnames
      error_message = "The default VPC is 172.31.0.0/16 with DNS support and hostnames."
    }
  }
}

data "aws_subnets" "default" {
  filter {
    name   = "vpc-id"
    values = [data.aws_vpc.default.id]
  }

  filter {
    name   = "default-for-az"
    values = ["true"]
  }

  lifecycle {
    postcondition {
      condition     = length(self.ids) == 3
      error_message = "The default VPC has a default subnet in each of three zones."
    }
  }
}

data "aws_security_group" "default" {
  name   = "default"
  vpc_id = data.aws_vpc.default.id
}

data "aws_availability_zones" "available" {
  state = "available"
}

data "aws_vpc" "prod_by_id" {
  id = "vpc-0a1b2c3d4e5f60718"

  lifecycle {
    postcondition {
      condition     = self.cidr_block == "10.0.0.0/16" && self.tags["Name"] == "prod" && !self.default
      error_message = "The declared VPC has its CIDR block and tags."
    }
  }
}

data "aws_vpc" "prod" {
  tags = {
    Name = "prod"
  }

  lifecycle {
    postcondition {
      condition     = self.id == data.aws_vpc.prod_by_id.id
      error_message = "The tag filter finds the VPC the id does."
    }
  }
}

data "aws_subnets" "private" {
  filter {
    name   = "vpc-id"
    values = [data.aws_vpc.prod.id]
  }

  tags = {
    Tier = "private"
  }

  lifecycle {
    postcondition {
      condition     = length(self.ids) == 2
      error_message = "Two of the declared subnets are tagged private."
    }
  }
}

data "aws_subnet" "private" {
  for_each = toset(data.aws_subnets.private.ids)
  id       = each.value

  lifecycle {
    postcondition {
      condition     = startswith(self.cidr_block, "10.0.") && startswith(self.availability_zone, local.region) && self.vpc_id == data.aws_vpc.prod.id
      error_message = "A declared subnet has its CIDR block, zone and VPC."
    }
  }
}

# No vpc_id: the group is in the default VPC.
resource "aws_security_group" "default_vpc" {
  name        = "${var.name_prefix}-default-vpc"
  description = "In the default VPC"

  lifecycle {
    postcondition {
      condition     = self.vpc_id == data.aws_vpc.default.id
      error_message = "A group without vpc_id is in the default VPC."
    }
  }
}

resource "aws_security_group" "inline" {
  name_prefix = "${var.name_prefix}-inline-"
  description = "Inline rules"
  vpc_id      = data.aws_vpc.prod.id

  ingress {
    description     = "https from the VPC and the app group"
    from_port       = 443
    to_port         = 443
    protocol        = "tcp"
    cidr_blocks     = [data.aws_vpc.prod.cidr_block]
    security_groups = [aws_security_group.app.id]
  }

  dynamic "ingress" {
    for_each = local.updated ? [8080] : []
    content {
      from_port        = ingress.value
      to_port          = ingress.value
      protocol         = "tcp"
      ipv6_cidr_blocks = ["2001:db8::/32"]
    }
  }

  ingress {
    from_port = 0
    to_port   = 0
    protocol  = "-1"
    self      = true
  }

  egress {
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = local.updated ? ["10.0.0.0/8"] : ["0.0.0.0/0"]
  }

  # The update drops one tag (DeleteTags) and empties another, after which the
  # provider reads the group's tags with DescribeTags (ec2.md 2).
  tags = merge(
    {
      stage = local.updated ? "updated" : "created"
      note  = local.updated ? "" : "created"
    },
    local.updated ? {} : { dropped = "yes" },
  )
}

resource "aws_security_group" "app" {
  name        = "${var.name_prefix}-app"
  description = "Rules managed as resources of their own"
  vpc_id      = data.aws_vpc.prod.id
}

resource "aws_vpc_security_group_ingress_rule" "http" {
  security_group_id = aws_security_group.app.id
  description       = local.updated ? "moved" : "http"
  ip_protocol       = "tcp"
  from_port         = local.updated ? 8080 : 80
  to_port           = local.updated ? 8080 : 80
  cidr_ipv4         = data.aws_vpc.prod.cidr_block

  tags = {
    stage = local.updated ? "updated" : "created"
  }
}

# AWS returns the owner of a referenced group, and the provider drops it from
# referenced_security_group_id only when it is the provider's own account,
# which the shared provider block keeps it from learning (ec2.md 2). This one
# reads its account from GetCallerIdentity.
provider "aws" {
  alias  = "account"
  region = var.region
}

resource "aws_vpc_security_group_ingress_rule" "from_group" {
  provider = aws.account

  security_group_id            = aws_security_group.app.id
  ip_protocol                  = "-1"
  referenced_security_group_id = aws_security_group.app.id
}

resource "aws_vpc_security_group_egress_rule" "all" {
  security_group_id = aws_security_group.app.id
  ip_protocol       = "-1"
  cidr_ipv4         = local.updated ? "10.0.0.0/8" : "0.0.0.0/0"
}

# Fixture: the functions attached to a VPC.
data "aws_iam_policy_document" "ec2_assume" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "ec2_exec" {
  name               = "${var.name_prefix}-exec"
  assume_role_policy = data.aws_iam_policy_document.ec2_assume.json
}

resource "aws_iam_role_policy_attachment" "ec2_vpc_access" {
  role       = aws_iam_role.ec2_exec.name
  policy_arn = "arn:${local.partition}:iam::aws:policy/service-role/AWSLambdaVPCAccessExecutionRole"
}

data "archive_file" "ec2_handler" {
  type        = "zip"
  output_path = "${var.artifacts_dir}/ec2-handler.zip"

  source {
    filename = "handler.py"
    content  = file("${var.functions_dir}/python-handler/handler.py")
  }
}

resource "aws_lambda_function" "attached" {
  function_name    = "${var.name_prefix}-attached"
  role             = aws_iam_role.ec2_exec.arn
  runtime          = "python3.13"
  handler          = "handler.handler"
  filename         = data.archive_file.ec2_handler.output_path
  source_code_hash = data.archive_file.ec2_handler.output_base64sha256

  vpc_config {
    subnet_ids         = data.aws_subnets.private.ids
    security_group_ids = local.updated ? [aws_security_group.app.id, aws_security_group.inline.id] : [aws_security_group.app.id]
  }

  lifecycle {
    postcondition {
      condition     = self.vpc_config[0].vpc_id == data.aws_vpc.prod.id
      error_message = "The function reports the VPC of its subnets."
    }
  }

  depends_on = [aws_iam_role_policy_attachment.ec2_vpc_access]
}

# Ids EC2 does not hold, and a function that names no VPC. AWS refuses them;
# understudy accepts them, so a stack whose VPC is not declared still applies.
resource "aws_lambda_function" "made_up" {
  function_name    = "${var.name_prefix}-made-up"
  role             = aws_iam_role.ec2_exec.arn
  runtime          = "python3.13"
  handler          = "handler.handler"
  filename         = data.archive_file.ec2_handler.output_path
  source_code_hash = data.archive_file.ec2_handler.output_base64sha256

  vpc_config {
    subnet_ids         = ["subnet-12345678"]
    security_group_ids = ["sg-12345678"]
  }
}

output "ec2_zones" {
  value = data.aws_availability_zones.available.names
}

output "ec2_default_group" {
  value = data.aws_security_group.default.id
}

output "ec2_attached_function" {
  value = aws_lambda_function.attached.function_name
}
