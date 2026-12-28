# Plans with made-up answers from AWS: no account is needed.
mock_provider "aws" {
  mock_data "aws_subnets" {
    defaults = { ids = ["subnet-1", "subnet-2"] }
  }
  mock_resource "aws_batch_compute_environment" {
    defaults = { arn = "arn:aws:batch:eu-west-1:123456789012:compute-environment/video-encoder" }
  }
  mock_resource "aws_batch_job_queue" {
    defaults = { arn = "arn:aws:batch:eu-west-1:123456789012:job-queue/video-encoder" }
  }
  mock_resource "aws_iam_role" {
    defaults = { arn = "arn:aws:iam::123456789012:role/video-encoder-execution" }
  }
  mock_resource "aws_iam_access_key" {
    defaults = { id = "AKIDEXAMPLE", secret = "secret" }
  }
}

variables {
  region           = "eu-west-1"
  image            = "ghcr.io/example/encoder:1.0.0"
  encoder_env_file = "../encoder.env.example.json"
}

run "host_settings" {
  assert {
    condition     = output.host_env == "CLOUD_ENCODE_TARGET=arn:aws:batch:eu-west-1:123456789012:job-queue/video-encoder\nCLOUD_ENCODE_JOB_DEFINITION=video-encoder\nCLOUD_ENCODE_ACCESS_KEY_ID=AKIDEXAMPLE\nCLOUD_ENCODE_SECRET_ACCESS_KEY=secret\n"
    error_message = "Unexpected host settings."
  }
  assert {
    condition     = aws_batch_compute_environment.encoder.compute_resources[0].max_vcpus == 16 && aws_batch_compute_environment.encoder.compute_resources[0].type == "FARGATE_SPOT"
    error_message = "The limit must be two Spot machines."
  }
  assert {
    condition     = nonsensitive({ for v in jsondecode(aws_batch_job_definition.encoder.container_properties).environment : v.name => v.value }).DEST_BUCKET == "my-videos"
    error_message = "The encoder's settings are missing."
  }
}
