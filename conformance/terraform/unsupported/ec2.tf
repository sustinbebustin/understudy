# What EC2 here does not do: run.sh applies this beside ec2.tf, expects each
# create to fail, and checks that Terraform prints why.

resource "aws_vpc" "managed" {
  cidr_block = "10.1.0.0/16"
}

resource "aws_subnet" "managed" {
  vpc_id     = "vpc-0a1b2c3d4e5f60718"
  cidr_block = "10.0.200.0/24"
}
