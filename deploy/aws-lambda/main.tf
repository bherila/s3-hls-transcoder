# Cloud encoding on AWS Lambda. See ../README.md for the steps.

terraform {
  required_version = ">= 1.9"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }
}

provider "aws" {
  region = var.region
}

variable "region" {
  description = "AWS region. One near the buckets is fastest."
  type        = string
}

variable "name" {
  description = "Name of the function and everything around it."
  type        = string
  default     = "video-encoder"
}

variable "image_tag" {
  description = "Tag of the transcoder image in this module's repository. Must be the version the host runs."
  type        = string
}

variable "architecture" {
  description = "arm64 or x86_64. Must be the platform of the image that was copied."
  type        = string
  default     = "arm64"
  validation {
    condition     = contains(["arm64", "x86_64"], var.architecture)
    error_message = "Use arm64 or x86_64."
  }
}

variable "memory_mb" {
  description = "Memory of one encode. Lambda gives CPU in proportion: 10240 MB is 6 vCPU. New accounts may be limited to 3008."
  type        = number
  default     = 10240
}

variable "disk_mb" {
  description = "Disk of one encode, for the source and its output. At most 10240."
  type        = number
  default     = 10240
}

variable "encoder_env_file" {
  description = "JSON file with the encoder's environment (../encoder.env.example.json)."
  type        = string
  default     = "../encoder.env.json"
}

locals {
  encoder_env = sensitive(jsondecode(file(var.encoder_env_file)))
}

# Lambda only runs images from a repository in the same account and region.
resource "aws_ecr_repository" "encoder" {
  name                 = var.name
  image_tag_mutability = "IMMUTABLE"
  force_delete         = true
}

resource "aws_ecr_lifecycle_policy" "encoder" {
  repository = aws_ecr_repository.encoder.name
  policy = jsonencode({
    rules = [{
      rulePriority = 1
      description  = "Keep the last three versions"
      selection    = { tagStatus = "any", countType = "imageCountMoreThan", countNumber = 3 }
      action       = { type = "expire" }
    }]
  })
}

resource "aws_iam_role" "encoder" {
  name = var.name
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
}

# Logs only: the buckets are reached with the keys in the encoder's environment.
resource "aws_iam_role_policy" "logs" {
  name = "logs"
  role = aws_iam_role.encoder.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
      Resource = "${aws_cloudwatch_log_group.encoder.arn}:*"
    }]
  })
}

resource "aws_cloudwatch_log_group" "encoder" {
  name              = "/aws/lambda/${var.name}"
  retention_in_days = 14
}

resource "aws_lambda_function" "encoder" {
  function_name = var.name
  role          = aws_iam_role.encoder.arn
  package_type  = "Image"
  image_uri     = "${aws_ecr_repository.encoder.repository_url}:${var.image_tag}"
  architectures = [var.architecture]
  timeout       = 1800 # the most Lambda allows on demand
  memory_size   = var.memory_mb

  ephemeral_storage {
    size = var.disk_mb
  }

  image_config {
    entry_point = ["/usr/local/bin/cloudencoder"]
  }

  environment {
    variables = local.encoder_env
  }

  depends_on = [aws_iam_role_policy.logs]
}

# The host decides what happens to a failed encode, so Lambda must not retry.
resource "aws_lambda_function_event_invoke_config" "encoder" {
  function_name                = aws_lambda_function.encoder.function_name
  maximum_retry_attempts       = 0
  maximum_event_age_in_seconds = 1800
}

# The host's own credentials: they can start an encode and nothing else.
resource "aws_iam_user" "host" {
  name = "${var.name}-host"
}

resource "aws_iam_user_policy" "host" {
  name = "invoke"
  user = aws_iam_user.host.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "lambda:InvokeFunction"
      Resource = aws_lambda_function.encoder.arn
    }]
  })
}

resource "aws_iam_access_key" "host" {
  user = aws_iam_user.host.name
}

output "repository" {
  description = "Where to copy the transcoder image."
  value       = aws_ecr_repository.encoder.repository_url
}

output "host_env" {
  description = "Settings for the host. Read them with: terraform output -raw host_env"
  sensitive   = true
  value       = <<-EOT
    CLOUD_ENCODE_TARGET=${aws_lambda_function.encoder.arn}
    CLOUD_ENCODE_ACCESS_KEY_ID=${aws_iam_access_key.host.id}
    CLOUD_ENCODE_SECRET_ACCESS_KEY=${aws_iam_access_key.host.secret}
  EOT
}
