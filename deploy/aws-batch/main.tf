# Cloud encoding on AWS Fargate Spot, run by AWS Batch. Each job gets its own
# container, and nothing runs in between. See ../README.md for the steps.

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
  description = "Name of everything here."
  type        = string
  default     = "video-encoder"
}

variable "image" {
  description = "The transcoder image, by version tag or digest. Must be public, and the version the host runs."
  type        = string
}

variable "architecture" {
  description = "ARM64 (cheaper) or X86_64."
  type        = string
  default     = "ARM64"
  validation {
    condition     = contains(["ARM64", "X86_64"], var.architecture)
    error_message = "Use ARM64 or X86_64."
  }
}

variable "vcpu" {
  description = "CPUs of one encode: 4, 8, 16 or 32."
  type        = number
  default     = 8
}

variable "memory_mb" {
  description = "Memory of one encode. Fargate takes 16384 to 61440 with 8 vCPU, and other ranges with other sizes."
  type        = number
  default     = 16384
}

variable "disk_gb" {
  description = "Disk of one encode, for the image, the source and its output: 21 to 200."
  type        = number
  default     = 100
}

variable "max_machines" {
  description = "Most encodes at once. This is the spending limit on AWS's side."
  type        = number
  default     = 2
}

variable "encoder_env_file" {
  description = "JSON file with the encoder's environment (../encoder.env.example.json)."
  type        = string
  default     = "../encoder.env.json"
}

locals {
  encoder_env = sensitive(jsondecode(file(var.encoder_env_file)))
}

# The region's default network. The encoder only calls out, so nothing may call in.
data "aws_vpc" "default" {
  default = true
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
}

resource "aws_security_group" "encoder" {
  name        = var.name
  description = "Outbound only"
  vpc_id      = data.aws_vpc.default.id

  egress {
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["0.0.0.0/0"]
  }
}

resource "aws_cloudwatch_log_group" "encoder" {
  name              = "/aws/batch/${var.name}"
  retention_in_days = 14
}

# Lets Fargate write the logs. The encoder itself gets no AWS rights: the
# buckets are reached with the keys in its environment.
resource "aws_iam_role" "execution" {
  name = "${var.name}-execution"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "ecs-tasks.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy" "logs" {
  name = "logs"
  role = aws_iam_role.execution.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
      Resource = "${aws_cloudwatch_log_group.encoder.arn}:*"
    }]
  })
}

resource "aws_batch_compute_environment" "encoder" {
  name = var.name
  type = "MANAGED"

  compute_resources {
    type               = "FARGATE_SPOT"
    max_vcpus          = var.vcpu * var.max_machines
    subnets            = data.aws_subnets.default.ids
    security_group_ids = [aws_security_group.encoder.id]
  }
}

resource "aws_batch_job_queue" "encoder" {
  name     = var.name
  state    = "ENABLED"
  priority = 1

  compute_environment_order {
    order               = 1
    compute_environment = aws_batch_compute_environment.encoder.arn
  }
}

resource "aws_batch_job_definition" "encoder" {
  name                  = var.name
  type                  = "container"
  platform_capabilities = ["FARGATE"]

  container_properties = jsonencode({
    image            = var.image
    command          = ["/usr/local/bin/cloudencoder"]
    executionRoleArn = aws_iam_role.execution.arn
    environment      = [for name, value in local.encoder_env : { name = name, value = value }]
    resourceRequirements = [
      { type = "VCPU", value = tostring(var.vcpu) },
      { type = "MEMORY", value = tostring(var.memory_mb) },
    ]
    ephemeralStorage     = { sizeInGiB = var.disk_gb }
    runtimePlatform      = { cpuArchitecture = var.architecture, operatingSystemFamily = "LINUX" }
    networkConfiguration = { assignPublicIp = "ENABLED" } # the way out: these subnets have no NAT
    logConfiguration = {
      logDriver = "awslogs"
      options = {
        awslogs-group         = aws_cloudwatch_log_group.encoder.name
        awslogs-region        = var.region
        awslogs-stream-prefix = "encode"
      }
    }
  })

  # Start again only when AWS took the machine back. The host decides what
  # happens to an encode that failed.
  retry_strategy {
    attempts = 5
    evaluate_on_exit {
      action           = "RETRY"
      on_status_reason = "Your Spot Task was interrupted*"
    }
    evaluate_on_exit {
      action       = "RETRY"
      on_exit_code = "75" # cmd/cloudencoder was interrupted
    }
    evaluate_on_exit {
      action    = "EXIT"
      on_reason = "*"
    }
  }

  # A second limit: the encoder stops itself at the job's own.
  timeout {
    attempt_duration_seconds = 86400
  }

  depends_on = [aws_iam_role_policy.logs]
}

# The host's own credentials: they can start an encode and nothing else.
resource "aws_iam_user" "host" {
  name = "${var.name}-host"
}

resource "aws_iam_user_policy" "host" {
  name = "submit"
  user = aws_iam_user.host.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Action = "batch:SubmitJob"
      Resource = [
        aws_batch_job_queue.encoder.arn,
        aws_batch_job_definition.encoder.arn_prefix,
        "${aws_batch_job_definition.encoder.arn_prefix}:*",
      ]
    }]
  })
}

resource "aws_iam_access_key" "host" {
  user = aws_iam_user.host.name
}

output "host_env" {
  description = "Settings for the host. Read them with: terraform output -raw host_env"
  sensitive   = true
  value       = <<-EOT
    CLOUD_ENCODE_TARGET=${aws_batch_job_queue.encoder.arn}
    CLOUD_ENCODE_JOB_DEFINITION=${aws_batch_job_definition.encoder.name}
    CLOUD_ENCODE_ACCESS_KEY_ID=${aws_iam_access_key.host.id}
    CLOUD_ENCODE_SECRET_ACCESS_KEY=${aws_iam_access_key.host.secret}
  EOT
}
