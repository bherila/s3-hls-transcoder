# Plans with made-up answers from AWS: no account is needed.
mock_provider "aws" {
  mock_resource "aws_lambda_function" {
    defaults = { arn = "arn:aws:lambda:eu-west-1:123456789012:function:video-encoder" }
  }
  mock_resource "aws_iam_role" {
    defaults = { arn = "arn:aws:iam::123456789012:role/video-encoder" }
  }
  mock_resource "aws_iam_access_key" {
    defaults = { id = "AKIDEXAMPLE", secret = "secret" }
  }
}

variables {
  region           = "eu-west-1"
  image_tag        = "1.0.0"
  encoder_env_file = "../encoder.env.example.json"
}

run "host_settings" {
  assert {
    condition     = output.host_env == "CLOUD_ENCODE_TARGET=arn:aws:lambda:eu-west-1:123456789012:function:video-encoder\nCLOUD_ENCODE_ACCESS_KEY_ID=AKIDEXAMPLE\nCLOUD_ENCODE_SECRET_ACCESS_KEY=secret\n"
    error_message = "Unexpected host settings."
  }
  assert {
    condition     = aws_lambda_function_event_invoke_config.encoder.maximum_retry_attempts == 0
    error_message = "Lambda must not retry an encode."
  }
}
